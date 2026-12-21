package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "xbot/logger"

	"xbot/storage/internal"

	_ "modernc.org/sqlite"
)

// DB wraps a SQLite database connection with schema management.
// Uses WAL mode with a read-write pool (max 4 conns) for concurrent reads.
// WAL allows one writer + multiple readers simultaneously, so API read
// queries (session-tree, get_history, get_context_usage) don't block on
// agent writes (IncrementalPersist, SaveState).
//
// busy_timeout is set via DSN (_pragma) so ALL connections in the pool
// retry on SQLITE_BUSY, not just the first one. This is critical when
// MaxOpenConns > 1 — without DSN-level pragma, only the first connection
// gets busy_timeout, and concurrent writes on other connections fail
// immediately with SQLITE_BUSY.
type DB struct {
	conn         *sql.DB
	holder       *connHolder // 仅文件库：全进程共享的连接池间接层（WAL 自愈要换池）
	path         string
	closed       atomic.Bool // Close 幂等（D-01）
	mu           sync.RWMutex
	historyLocks [historyLockStripes]sync.Mutex

	// writeMu serializes EVERY in-process write transaction.
	//
	// SQLite allows exactly one writer at a time; WAL only removes the
	// reader/writer conflict. The DSN's busy_timeout(10000) makes a second
	// writer wait — but the modernc (pure-Go) driver can return SQLITE_BUSY on
	// the **write-lock acquisition path without consulting the busy handler**
	// (the same hole user_token_usage.go originally worked around with its own
	// writeMu). Under a large multi-agent orchestration many sessions/SubAgents
	// (each its own tenant) write concurrently, so a collision used to abort a
	// whole turn — 2026-09-18 P0:
	//   `persist message batch: begin immediate history write:
	//    database is locked (5) (SQLITE_BUSY)` (20 iterations of work lost).
	//
	// Serializing in-process removes the collision at the SOURCE — no retries,
	// no fallbacks, no defensive busy-checks. SQLite itself serializes writers,
	// so the gate costs nothing in write throughput; it only prevents the
	// driver-level collision. EVERY write transaction in this package MUST hold
	// it for the whole BEGIN..COMMIT window.
	writeMu sync.Mutex

	// WAL observability (see logWALState). Remembers the last observed
	// <db>-wal file so that a replacement (unlink + recreate) — which is how
	// committed frames can end up in a file that no longer has a name — is
	// logged instead of passing silently. Guarded by walMu.
	walMu       sync.Mutex
	lastWALInfo os.FileInfo
	lastWALSize int64

	// lockFile 持有 <db>.lock 上的 flock(LOCK_EX)。进程存活期间一直持有，
	// Close 或进程退出（含崩溃）时由 OS 释放。
	//
	// 存在理由（2026-10-21 主库损坏事故）：SQLite 的 WAL 多进程共享只在
	// 各进程都通过 SQLite 加锁时才安全；一旦有两个 xbot 实例（例如从
	// /tmp/xbot-team 误启动、没设 XBOT_HOME 而落到生产库的那个）打开同一个
	// 文件，先退出的实例会 checkpoint 并 unlink 掉 -wal，正在写的实例随即
	// 读到结构损坏的页 —— `database disk image is malformed (11)`，
	// page 248/247/4 全坏，只能从备份恢复。
	//
	// 独占锁把这种事故变成「第二个实例启动失败」，生产实例不受影响。
	lockFile *os.File
}

const schemaVersion = 85
const historyLockStripes = 64

// dbLockEntry 是进程内对某个数据库文件持有的 flock，带引用计数。
//
// 为什么需要引用计数：本进程内有多处独立 `sqlite.Open()` 同一个主库
// （serverapp 的 sharedDB / tokenDB、storage.MigrateMemoryToFiles、
// session.MultiTenant），而 Linux 的 flock 是 **open file description** 级 ——
// 同一个进程再次 open + flock(LOCK_EX) 会失败（EWOULDBLOCK）。所以锁必须按
// 路径复用：第一次真正 flock，后续 Open 只增加引用计数，最后一个 Close 才释放。
type dbLockEntry struct {
	f    *os.File
	refs int
}

var dbLocks = struct {
	mu sync.Mutex
	m  map[string]*dbLockEntry
}{m: make(map[string]*dbLockEntry)}

// normalizeDBPath canonicalizes a SQLite file path for process-wide registry keys
// (flock table, shared connection pool table) so relative/uncleaned variants of
// the same file share one lock, one pool, and one writeMu.
func normalizeDBPath(path string) string {
	if path == "" || path == ":memory:" {
		return path
	}
	if abs, err := filepath.Abs(path); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(path)
}

// writeMutex returns the process-wide write mutex for this DB's underlying file.
// All *DB handles opened for the same file share holder.writeMu; :memory: DBs
// (no shared holder) use their own local writeMu.
func (db *DB) writeMutex() *sync.Mutex {
	if db.holder != nil {
		return &db.holder.writeMu
	}
	return &db.writeMu
}

// acquireDBLock 取得（必要时创建）该路径的进程级独占锁。
//
// 为什么不用 SQLite 自己的锁：SQLite 的多进程锁只在**所有参与者都通过 SQLite
// 访问**时成立。它能防止同时写，但**无法阻止**第二个进程在退出时 checkpoint
// 并 unlink 掉 -wal —— 那正是 2026-10-21 主库被写坏的原因（page 248/247/4
// 全部 malformed，只能从 pre-v75 备份恢复）。flock 是内核级的「同一时刻只有
// 一个进程持有」，第二个进程在打开数据库之前就被拦住，生产实例不受影响。
func acquireDBLock(path string) (*os.File, error) {
	key := normalizeDBPath(path)
	dbLocks.mu.Lock()
	defer dbLocks.mu.Unlock()

	if e, ok := dbLocks.m[key]; ok {
		e.refs++
		return e.f, nil
	}

	lockPath := key + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open database lock file %s: %w", lockPath, err)
	}
	if err := flockExclusive(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("database %s is already in use by another xbot process (flock %s: %w) "+
			"— refusing to open it: two processes sharing one WAL database can corrupt it",
			key, lockPath, err)
	}
	// 记录持锁者 PID，便于排查「谁占着这个库」。
	_ = f.Truncate(0)
	if _, werr := f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0); werr != nil {
		log.WithError(werr).WithField("path", lockPath).Warn("Failed to record database lock owner pid")
	}
	dbLocks.m[key] = &dbLockEntry{f: f, refs: 1}
	return f, nil
}

// releaseDBLock 减少引用计数，归零时才真正释放 flock 并关闭锁文件（幂等）。
// 进程崩溃时 OS 也会释放锁。
func releaseDBLock(path string) {
	key := normalizeDBPath(path)
	dbLocks.mu.Lock()
	defer dbLocks.mu.Unlock()

	e, ok := dbLocks.m[key]
	if !ok {
		return
	}
	e.refs--
	if e.refs > 0 {
		return
	}
	delete(dbLocks.m, key)
	_ = funlock(e.f)
	_ = e.f.Close()
}

// Open opens or creates a SQLite database at the given path
// If the database doesn't exist, it will be created with the required schema
func Open(path string) (*DB, error) {
	// Ensure directory exists (skip for :memory: which is in-memory SQLite)
	if path != ":memory:" {
		dir := filepath.Dir(path)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
	}

	// ── 数据安全（2026-09-16 用户要求：防止 xbot-cli 运行覆盖已有 db 数据）──
	// 设计铁律：**启动路径永不阻塞**。xbot-server 由 supervisor 托管，这里一旦返回错误
	// 就会形成「启动失败 → 自动重启 → 再失败」的崩溃循环，所以只做**告警 + 数据保全**：
	//   ① 文件存在但 0 字节 → 可能是新库（SQLite 首次写入前就是 0 字节），也可能是数据
	//      丢失现场 ⇒ 只 WARN（若同级有备份，一并把备份路径打出来）。
	//   ② 文件存在且非空但不是 SQLite → 只 WARN，绝不改写/截断该文件；是不是数据库交给
	//      驱动判定（驱动自己会报错，不需要我们额外制造一条启动失败路径）。
	//   ③ 文件不存在但同目录有备份 → 只 WARN 并列出备份路径（不自动恢复、不阻塞启动）。
	//
	// ⛔ 严禁在 sharedConnRefs(path) > 0 时调用 verifySQLiteHeader(path)！
	// Linux 的 POSIX fcntl 字节锁是进程级（process-wide）而非 fd 级的：只要本进程对
	// 同一个 inode 打开任意 fd 再 close(fd)（正是 verifySQLiteHeader 里的
	// os.Open + defer f.Close），内核就会无条件释放本进程在该 inode 上持有的**全部**
	// POSIX 锁 —— 包括 openPinnedGuard 为防止外部进程 unlink WAL 而持有的
	// SQLITE_LOCK_SHARED 读锁！这正是 2026-11-18 主库脑裂损坏的真凶：启动时第二次
	// sqlite.Open(xbot.db)（MigrateMemoryToFiles）调了 verifySQLiteHeader，一关 fd
	// 就把第一次 Open 建立的 SQLite POSIX 锁全清光了，导致后续外部 python3 连接退出时
	// 误判「无其它连接」而 unlink 掉活体 xbot.db-wal。
	if path != ":memory:" && sharedConnRefs(path) == 0 {
		if fi, statErr := os.Stat(path); statErr == nil {
			if fi.Size() == 0 {
				if baks := siblingDBBackups(path); len(baks) > 0 {
					log.WithFields(log.Fields{"path": path, "backups": baks}).
						Warn("Database file exists but is EMPTY (0 bytes) and backup(s) exist — if this is unexpected data loss, STOP and restore from a backup; continuing")
				} else {
					log.WithField("path", path).
						Warn("Database file exists but is EMPTY (0 bytes) — treating as a fresh database (normal before the first write)")
				}
			} else if hdrErr := verifySQLiteHeader(path); hdrErr != nil {
				log.WithFields(log.Fields{"path": path, "reason": hdrErr.Error()}).
					Warn("Database file does not start with the SQLite magic — leaving it untouched (never truncated/overwritten); the driver will report an error if it is not a database")
			}
		} else if os.IsNotExist(statErr) {
			if baks := siblingDBBackups(path); len(baks) > 0 {
				log.WithFields(log.Fields{"path": path, "backups": baks}).
					Warn("Creating a NEW empty database while backup(s) exist — if you did not expect an empty database, STOP and restore from one of the backups listed above")
			} else {
				log.WithField("path", path).
					Warn("Creating a NEW empty database file (none existed). If this is unexpected, STOP and restore from backup.")
			}
		}
	}

	// 进程级独占锁：在打开数据库**之前**取 flock。第二个实例在这里就失败，
	// 绝不会走到「共享同一个 WAL 文件」那一步。
	var lockFile *os.File
	if path != ":memory:" {
		lf, lockErr := acquireDBLock(path)
		if lockErr != nil {
			return nil, lockErr
		}
		lockFile = lf
	}

	// 主库连接池：MaxIdleConns(4)（常驻热连接，主库是全局单点）；会话库走
	// openSQLite 的会话参数（MaxIdleConns(1) + ConnMaxIdleTime，见 OpenSessionDB）。
	db, err := openSQLite(path, 8, 0) // maxIdle=8 ⇒ MaxOpenConns=64（见 sessiondb.go 注释）
	if err != nil {
		releaseDBLock(path)
		return nil, err
	}
	db.lockFile = lockFile

	// Initialize schema
	if err := db.initSchema(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize schema: %w", err)
	}

	// 启动兜底（幂等）：补建「不在迁移链里、可能整库都没有」的表 —— oauth_tokens 与
	// agent 记忆表（xbot_short_term_memories / xbot_long_term_memories）。本地/生产库
	// 都已是当前版本，initSchema 在 version == schemaVersion 时直接 return，不会补这类表，
	// 所以必须在这里补；否则 OAuth 登录/记忆功能会撞 no such table。
	// 铁律：ensureStartupSchema **不返回错误**，只打 WARN —— 启动路径永不阻塞。
	{
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		ensureStartupSchema(ctx, db)
		cancel()
	}

	db.openPinnedGuard()

	log.WithFields(log.Fields{"path": path, "caller": callerTag(1)}).Info("SQLite database opened")
	db.logWALState("open")
	return db, nil
}

// pinnedGuardEnabled 允许测试关闭 pinned 守护连接（walguard_test 要模拟"无防护"
// 状态下外部 unlink 的自愈路径 —— pinned 会让 -wal 在删除后立刻重建，破坏其
// precondition）。生产恒为 true。
var pinnedGuardEnabled = true

// openPinnedGuard 在共享 connHolder 上建立常驻守护连接（见 connHolder.pinned）。
// 只做一件事：让本进程永远持有一个打开的 WAL 句柄，使外部进程的 open+close
// 不再被 SQLite 判定为「最后一个连接」。失败不阻塞启动（只告警）。
func (db *DB) openPinnedGuard() {
	if !pinnedGuardEnabled || db.path == ":memory:" || db.holder == nil {
		return
	}
	h := db.holder
	h.mu.Lock()
	if h.pinned != nil {
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	pdb := openPinnedConn(db.path)
	if pdb == nil {
		return
	}
	h.mu.Lock()
	if h.pinned == nil {
		h.pinned = pdb
	} else {
		_ = pdb.Close() // 并发 Open 竞争：保留已有的
	}
	h.mu.Unlock()
	log.WithField("path", db.path).Debug("pinned guard connection established — external open/close can no longer unlink WAL")
}

// historyLock serializes compound history operations using a bounded striped
// lock table. Different tenants normally proceed independently, while the
// fixed stripe count avoids retaining one mutex for every historical tenant.
func (db *DB) historyLock(tenantID int64) *sync.Mutex {
	stripe := uint64(tenantID) % uint64(len(db.historyLocks))
	return &db.historyLocks[stripe]
}

// Close closes the database connection.
//
// It logs the caller and the WAL file state: closing the LAST connection to a
// WAL database checkpoints and DELETES the -wal file. An unexpected closer (a
// component that opens/closes the same database on its own) is therefore
// enough to reset the WAL of a connection that is still writing — exactly the
// class of event that lost ~2 minutes of committed writes on 2026-09-17.
func (db *DB) Close() error {
	// 幂等：同一 handle 被 Close 两次时，不得再减一次引用计数。
	// 2026-10-22 审计 D-01 实证：Open 两次 → a.Close() 两次 → b 还活着，
	// 但锁已 LOCK_UN，子进程成功开库（正是 10-21 事故要拦的那一步）。
	if !db.closed.CompareAndSwap(false, true) {
		return nil
	}
	// pinned 由共享 connHolder 持有（换池时自愈一并重建），这里不单独关闭：
	// 同一路径可能有多个 DB handle，提前关 pinned 会让外部进程的下一次 open+close
	// 重新被判定为"最后一个连接"。它随 holder 的最后一个引用一起释放。
	db.mu.Lock()
	defer db.mu.Unlock()
	// D-02（2026-10-22 审计）：conn.Close() 失败时也必须释放锁并清空 conn。
	// 旧实现错误路径直接 return，而 closed 已置 true ⇒ 再次 Close 直接返回 nil，
	// 引用计数永久泄漏、锁永不释放（比不修更糟）。
	var closeErr error
	if db.conn != nil {
		// 共享连接池：这里只释放**本 handle 的引用**，只有最后一个持有者
		// 才会真正 Close。否则一个短连接（migrate / tokenDB / 某个即开即关的
		// 调用点）关库时，SQLite 会认为「这一连接集的最后一条连接结束了」并
		// checkpoint + unlink -wal，而常驻池仍持有那个 fd —— 后续写入只能落进
		// 一个没有目录项的 inode（2026-10-27 生产实证：4MB/1015 帧）。
		if db.path == ":memory:" {
			closeErr = db.conn.Close()
		} else {
			closeErr = releaseSharedConn(db.path)
		}
		// Deliberately NOT setting db.conn = nil: a closed *sql.DB is safe to
		// call (every method returns sql.ErrDBClosed) whereas a nil one panics
		// inside database/sql when it locks db.mu. Late goroutines that touch
		// the database during shutdown — e.g. DestroySession →
		// deleteSessionDBFile → GetTenantDBInfo, or the background sub-agent
		// teardown path — used to take the whole process down through a
		// recovered nil dereference. Keeping the handle turns that class of bug
		// into an ordinary error the caller can log. Lifecycle is unchanged:
		// the *sql.DB is owned by this DB struct, so no extra retention.
		if closeErr != nil {
			log.WithFields(log.Fields{"path": db.path, "error": closeErr.Error()}).Warn("SQLite close returned error")
		} else {
			log.WithFields(log.Fields{"path": db.path, "caller": callerTag(1)}).Info("SQLite database closed")
		}
		// Close 之后 SQLite 会 checkpoint 并**正常删除** -wal 文件。
		// 这里若继续用 logWALState 的"上次有、这次没有 ⇒ 异常"判定，
		// 每一次正常关闭都会打出 committed-data-loss 签名（2026-10-26 误报）。
		db.logWALStateFinal("close")
	}
	// 释放进程级独占锁：必须在 conn.Close() 之后（checkpoint 已做完），
	// 且无论 Close 成败都要释放。
	releaseDBLock(db.path)
	db.lockFile = nil
	if closeErr != nil {
		return fmt.Errorf("close database: %w", closeErr)
	}
	return nil
}

// callerTag renders "file.go:line" for the caller `skip` frames up the stack.
// Used to record WHO opened/closed the database: the 2026-09-17 incident showed
// the set of callers matters — a second opener/closer of the same file is
// enough to reset the WAL of a connection that is still writing.
func callerTag(skip int) string {
	if _, file, line, ok := runtime.Caller(skip + 1); ok {
		return fmt.Sprintf("%s:%d", filepath.Base(file), line)
	}
	return "?"
}

// walAnomaly classifies the current WAL observation against the previous one:
//
//	"missing"  — a WAL existed at the previous observation and the path is now
//	             GONE while the connection is still open. This is the primary
//	             signature: the file was unlinked, so every frame written into it
//	             afterwards lives in a file with no name left (acknowledged to
//	             callers, unreachable to everyone else, lost when the process
//	             dies). It cannot be fooled by filesystem inode reuse.
//	"replaced" — the path holds a DIFFERENT file than before (os.SameFile).
//	             Best effort only: a recycled inode can hide this case, which is
//	             why "missing" carries the weight.
//	""         — nothing anomalous (first observation, or the same file).
func walAnomaly(prevInfo os.FileInfo, curPresent bool, curInfo os.FileInfo) string {
	if prevInfo != nil && !curPresent {
		return "missing"
	}
	if prevInfo != nil && curPresent && curInfo != nil && !os.SameFile(prevInfo, curInfo) {
		return "replaced"
	}
	return ""
}

// suppressWALAnomaly drops anomalies that are a normal consequence of the
// operation being logged rather than evidence of data loss.
//
// ⚠️ 2026-10-27 修正：上一版把 `checkpoint(TRUNCATE)` 也放进抑制范围，理由是
// "TRUNCATE 会删掉并重建 -wal，inode 变化是设计内行为"。**那个理由是错的，而且
// 它掩盖了一起正在发生的事故。**
//
// 现场证据（生产 pid 1024363）：
//
//	fd 11,14,16,...(8 个) → xbot.db-wal (deleted)  inode 2908514, 4,181,832 B
//	磁盘上的 -wal                                  inode 2930465, size = 0
//
// 即：**一个 4MB、含已提交帧的 WAL 被 unlink，进程仍持着它；磁盘上换了一个空
// inode。** 而 prevSize 只记录**上一次采样**时的大小 —— 如果上次采样时 WAL 恰好
// 是 0，中间写满 4MB、然后被 unlink，那么 `prevSize == 0` 成立，这条本该报警的
// REPLACED 就被静默吞掉了。用采样值判断"有没有帧可丢"根本不可靠。
//
// 所以规则收紧为：**inode 变了（replaced）一律不抑制**。文件被换掉就是要查的
// 信号，宁可每次重启多 1000 条告警，也不能让一次真事故躺在噪声里。
//
// 仅保留一种抑制：`missing` + `close` + `prevSize == 0`。关库时删除 -wal 是
// SQLite 的规定语义（最后一个连接关闭会 checkpoint 并 unlink），而且关库前必然
// 已经 checkpoint 过；此时文件不存在、上次采样也是空，没有任何帧可失去。
// prevSize > 0 的 missing 仍然照报（采样窗口里就有 2 条 prevSize=107152 的真事件）。
func suppressWALAnomaly(anomaly, where string, prevSize int64) string {
	if anomaly == "" {
		return anomaly
	}
	// replaced = inode 变了。任何情况下都不抑制 —— 这正是上面那 4MB 事故的形态。
	if anomaly == "replaced" {
		return anomaly
	}
	if prevSize != 0 {
		return anomaly
	}
	if anomaly == "missing" && where == "close" {
		return ""
	}
	return anomaly
}

// logWALState records and logs the state of the <db>-wal file (presence, size,
// mtime, and whether it disappeared/was replaced since the last observation).
// Log-only: it changes no behaviour and is safe to call from any goroutine.
func (db *DB) logWALState(where string) {
	if db == nil || db.path == "" || db.path == ":memory:" {
		return
	}
	fi, statErr := os.Stat(db.path + "-wal")
	present := statErr == nil && fi != nil

	db.walMu.Lock()
	prevInfo, prevSize := db.lastWALInfo, db.lastWALSize
	anomaly := suppressWALAnomaly(walAnomaly(prevInfo, present, fi), where, prevSize)
	db.lastWALInfo, db.lastWALSize = fi, 0
	if present {
		db.lastWALSize = fi.Size()
	}
	db.walMu.Unlock()

	fields := log.Fields{
		"path":          db.path,
		"where":         where,
		"wal_present":   present,
		"wal_prev_size": prevSize,
	}
	if present {
		fields["wal_size"] = fi.Size()
		fields["wal_mtime"] = fi.ModTime().Format(time.RFC3339)
	}
	switch anomaly {
	case "missing":
		log.WithFields(fields).Warn("WAL file DISAPPEARED while this connection is open — frames written after the unlink are unreachable (the 2026-09-17 committed-data-loss signature)")
		return
	case "replaced":
		log.WithFields(fields).Warn("WAL file was REPLACED (different file at the same path) — frames written to the previous WAL file are unreachable")
		return
	}
	if !present {
		log.WithFields(fields).Info("WAL file absent")
		return
	}
	log.WithFields(fields).Info("WAL state")
}

// logWALStateFinal records the WAL state AFTER the pool is closed, where the
// absence of -wal is the expected outcome: the last connection's Close()
// checkpoints and unlinks it. Unlike logWALState it never raises the
// "DISAPPEARED / committed-data-loss" warning, because that warning exists to
// catch a *live* connection losing its WAL — not the teardown path.
func (db *DB) logWALStateFinal(where string) {
	if db == nil || db.path == "" || db.path == ":memory:" {
		return
	}
	fi, err := os.Stat(db.path + "-wal")
	present := err == nil && fi != nil
	fields := log.Fields{"path": db.path, "where": where, "wal_present": present}
	if present {
		fields["wal_size"] = fi.Size()
		log.WithFields(fields).Info("WAL state after close")
		return
	}
	log.WithFields(fields).Info("WAL absent after close (expected: SQLite checkpointed and removed -wal)")
}

// CheckpointForShutdown copies every committed WAL frame into the main database
// file and resets the WAL.
//
// Call it on SIGTERM: AFTER the recovery markers have been written (they must
// land in the main file too) and AFTER the agent loops were cancelled, but
// BEFORE the teardown steps that can hang (webhook / dispatcher / plugins). A
// SIGKILL that arrives later (supervisor stopwaitsecs, OOM killer, kill -9)
// then can no longer lose data that was already acknowledged — it is in the
// main database file, not only in the WAL.
//
// Best effort by design: bounded by the connection's busy_timeout (10s), one
// retry, non-fatal for the caller, and the outcome is logged either way.
func (db *DB) CheckpointForShutdown() error {
	if db == nil {
		return nil
	}
	db.mu.RLock()
	path := db.path
	db.mu.RUnlock()
	conn := db.activeConn()
	if conn == nil {
		return nil
	}
	start := time.Now()
	var lastBusy, lastLog, lastMoved int
	for attempt := 1; attempt <= 2; attempt++ {
		busy, logFrames, moved, err := walCheckpointTruncate(conn)
		if err != nil {
			log.WithError(err).WithFields(log.Fields{"path": path, "attempt": attempt}).
				Warn("wal_checkpoint(TRUNCATE) failed during shutdown")
			return err
		}
		lastBusy, lastLog, lastMoved = busy, logFrames, moved
		log.WithFields(log.Fields{
			"path": path, "attempt": attempt, "busy": busy,
			"wal_frames": logFrames, "checkpointed": moved,
			"elapsed_ms": time.Since(start).Milliseconds(),
		}).Info("WAL checkpoint on shutdown")
		if busy == 0 {
			db.logWALState("checkpoint(TRUNCATE)")
			return nil
		}
		if attempt == 1 {
			time.Sleep(500 * time.Millisecond)
		}
	}
	db.logWALState("checkpoint(TRUNCATE)")
	return fmt.Errorf("wal_checkpoint(TRUNCATE) still busy (busy=%d log=%d checkpointed=%d) — a reader may still be active", lastBusy, lastLog, lastMoved)
}

// walCheckpointTruncate runs PRAGMA wal_checkpoint(TRUNCATE) and returns the
// (busy, log, checkpointed) counters SQLite reports for it.
func walCheckpointTruncate(conn *sql.DB) (busy, logFrames, checkpointed int, err error) {
	if scanErr := conn.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); scanErr != nil {
		// Some driver/path combinations do not return a row for an admin
		// pragma: fall back to Exec, which still performs the checkpoint.
		if _, execErr := conn.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); execErr != nil {
			return 0, 0, 0, fmt.Errorf("wal_checkpoint(TRUNCATE): %w", execErr)
		}
		return 0, 0, 0, nil
	}
	return busy, logFrames, checkpointed, nil
}

// Conn returns the underlying database connection.
//
// 文件库走 activeConn()：WAL 守卫（walguard.go）可能在运行期把池换成新的，
// 所有 handle 必须看到同一套池，否则会有人抱着已关闭的池继续读写。
func (db *DB) Conn() *sql.DB {
	return db.activeConn()
}

// activeConn 返回该 handle 当前真正使用的连接池。
func (db *DB) activeConn() *sql.DB {
	if db == nil {
		return nil
	}
	if db.holder != nil {
		return db.holder.get()
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.conn
}

// IsClosed reports whether Close has already been called on this handle.
//
// After Close, Conn() still returns the (already closed) *sql.DB so that a
// late caller gets sql.ErrDBClosed instead of dereferencing nil. That means
// "Conn() == nil" is no longer a valid liveness test — use IsClosed() for
// that, and keep handling the error from whatever query you run.
func (db *DB) IsClosed() bool {
	return db.closed.Load()
}

// initSchema creates the database schema if it doesn't exist, and runs migrations
func (db *DB) initSchema() error {
	conn := db.Conn()

	// Check if schema already exists by checking tenants table
	var tableName string
	err := conn.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name='tenants'").Scan(&tableName)
	if err == sql.ErrNoRows {
		if err := db.createSchema(); err != nil {
			return err
		}
		// createSchema creates the full schema at the current schemaVersion.
		// No migrations needed for fresh databases.
		return nil
	}
	if err != nil {
		return fmt.Errorf("check schema: %w", err)
	}

	// Schema exists — check version and run migrations
	var version int
	err = conn.QueryRow("SELECT version FROM schema_version LIMIT 1").Scan(&version)
	if err != nil {
		version = 1
	}

	// ── 数据安全（2026-09-16 用户要求：「我主要是想防止清除已有数据」）────────────
	// 既有库走迁移是**写主库**的操作，而迁移里含会删行的迁移（如 orphan 清理）。这里的
	// 保护全部是**非阻塞**的（铁律：启动路径永不阻塞 —— xbot-server 由 supervisor 托管，
	// 一旦返回错误就会「启动失败 → 自动重启 → 再失败」崩溃循环）：
	//   ① version > schemaVersion（旧二进制配新库）⇒ 只 WARN，**不跑任何迁移**（既有数据
	//      原样不动），照常启动；
	//   ② version < schemaVersion ⇒ **尽力**先整库备份（VACUUM INTO
	//      <db>.pre-v<from>-<UTC>.bak，与仓库既有迁移的备份约定一致）；备份失败只 WARN，
	//      **照常迁移、照常启动**。
	if version > schemaVersion {
		log.WithFields(log.Fields{"db_schema": version, "binary_schema": schemaVersion}).
			Warn("Stored schema version is NEWER than this binary supports; no migrations will run and existing data is left untouched")
		return nil
	}
	if version == schemaVersion {
		// 已有库也要补齐「后来才加入 schema 的表」：createSchema 只在建库时跑一次，
		// 迁移链只在版本变化时跑，两者都覆盖不到「同版本但缺某张表」的库
		// （真实案例：oauth_tokens 曾由 oauth 包惰性建表，从未启用过 OAuth 的库
		// 就没有这张表；改用存储层后没人建它 ⇒ 写入直接报 no such table）。
		return db.ensureAdditiveTables()
	}
	if db.path != "" && db.path != ":memory:" {
		// **确定性命名 + 已存在即跳过**：每个 from-version 最多留一份整库副本，
		// 迁移重试 / 崩溃重启都不会反复复制（用户 2026-09-16：库有 2.5GB，
		// 「迁移一次备份一次」太浪费空间）。命名与仓库既有约定一致：
		// migrateV61ToV62 → <db>.pre-v62.bak。
		backup := fmt.Sprintf("%s.pre-v%d.bak", db.path, version)
		if _, statErr := os.Stat(backup); os.IsNotExist(statErr) {
			escaped := strings.ReplaceAll(backup, "'", "''")
			if _, err := conn.Exec("VACUUM INTO '" + escaped + "'"); err != nil {
				log.WithFields(log.Fields{"path": db.path, "from_version": version, "reason": err.Error()}).
					Warn("Pre-migration backup FAILED (disk space?) — continuing with the migration; startup must never be blocked")
			} else {
				log.WithFields(log.Fields{"backup": backup, "from_version": version, "to_version": schemaVersion}).
					Info("Existing database backed up before schema migration (data safety)")
			}
		} else {
			log.WithField("backup", backup).
				Info("Pre-migration backup already exists for this schema version; reusing it (no extra copy)")
		}
	}
	return db.migrateSchema(version)
}

// ensureAdditiveTables creates tables that were added to the schema after a
// database was first created, without bumping schema_version.
//
// Why this exists: createSchema only runs on a brand-new database and the
// migration chain only runs when the version differs. A database already at the
// current version therefore never receives a newly-added table. That is not
// theoretical — oauth_tokens used to be created lazily by the OAuth package, so a
// database where OAuth was never enabled lacks it, and the backend-neutral token
// store then fails with "no such table: oauth_tokens".
//
// Every statement must be CREATE ... IF NOT EXISTS so this stays a no-op on
// databases that already have everything.
func (db *DB) ensureAdditiveTables() error {
	additive := `
CREATE TABLE IF NOT EXISTS oauth_tokens (
    provider TEXT NOT NULL,
    channel TEXT NOT NULL,
    chat_id TEXT NOT NULL,
    access_token TEXT NOT NULL,
    refresh_token TEXT,
    expires_at INTEGER NOT NULL,
    scopes TEXT,
    raw TEXT,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (provider, channel, chat_id)
);
CREATE INDEX IF NOT EXISTS oauth_tokens_expires_at ON oauth_tokens(expires_at);
CREATE TABLE IF NOT EXISTS agent_mailbox (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    channel TEXT NOT NULL,
    chat_id TEXT NOT NULL,
    sender_id TEXT NOT NULL DEFAULT '',
    sender_name TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL DEFAULT '',
    correlation_id TEXT NOT NULL DEFAULT '',
    idempotency_key TEXT NOT NULL DEFAULT '',
    priority INTEGER NOT NULL DEFAULT 0,
    content TEXT NOT NULL,
    metadata_json TEXT NOT NULL DEFAULT '{}',
    status TEXT NOT NULL DEFAULT 'pending',
    deliver_after INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_mailbox_target_status ON agent_mailbox(channel, chat_id, status, deliver_after, priority DESC, id ASC);
CREATE UNIQUE INDEX IF NOT EXISTS ux_mailbox_target_idem ON agent_mailbox(channel, chat_id, idempotency_key) WHERE idempotency_key IS NOT NULL AND idempotency_key <> '';
CREATE TABLE IF NOT EXISTS session_timeline (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id INTEGER NOT NULL,
    turn_id INTEGER NOT NULL DEFAULT 0,
    iteration INTEGER NOT NULL DEFAULT 0,
    block_kind TEXT NOT NULL,
    history_id INTEGER NOT NULL DEFAULT 0,
    summary_json TEXT NOT NULL DEFAULT '{}',
    detail_json TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);
` + sessionCatalogTableDDL
	if _, err := db.Conn().Exec(additive); err != nil {
		return fmt.Errorf("ensure additive tables: %w", err)
	}
	if err := ensureSessionCatalogIndexes(db.Conn()); err != nil {
		log.WithError(err).Warn("ensure session_catalog indexes/fts failed; catalog search/list may degrade")
	}
	if err := ensureV81LookupIndexes(db.Conn()); err != nil {
		log.WithError(err).Warn("ensure v81 lookup indexes failed; routing/timeline reads may stay slow")
	}
	// user_chats 的查询索引同样属于「同版本漂移」：老库可能有、新库缺，
	// 只在 createSchema 里声明覆盖不到已在运行的库。幂等 DDL，见 migrations.go。
	//
	// ⛔ 与 schema.go:530-551（idx_sm_tenant_turn 兜底）同约定：**索引失败只告警，
	// 绝不阻断 Open**。索引是纯优化，不是可用性前提 —— 只读库（backup 副本 /
	// mode=ro / 无 DDL 权限）或索引名被占用时 CREATE INDEX 必然失败，但库本身
	// 完全可读可用，只是 label/sort_order 子查询退化为扫表（慢一点而已）。
	// 让「补一条索引」把「能打开库」这个前提打掉，是拿启动铁律换优化（P0 回归，
	// 2026-10-30：2070457b 引入）。回归测试见 user_chats_index_test.go
	// TestUserChatsChannelChatIndexReadOnlyDBStillOpens。
	if err := ensureUserChatsLookupIndexes(db.Conn()); err != nil {
		log.WithError(err).Warn("ensure user_chats lookup indexes failed; label subquery may stay slow")
	}
	// v80 的三条 session_messages 部分索引同样按「同版本漂移」处理：迁移期失败
	// （只读库/无 DDL 权限）不阻断启动，这里每次 Open 幂等重试，同样只告警。
	if err := ensureSessionMessagesLookupIndexes(db.Conn()); err != nil {
		log.WithError(err).Warn("ensure session_messages lookup indexes failed; history reads may stay slow")
	}
	if _, err := db.Conn().Exec(messageFeedbackTableDDL); err != nil {
		log.WithError(err).Warn("ensure message_feedback table failed; continuing without it")
	}
	if _, err := db.Conn().Exec(backgroundTasksTableDDL + "\n" + llmFileHandlesTableDDL); err != nil {
		log.WithError(err).Warn("ensure background_tasks/llm_file_handles tables failed; continuing")
	}
	if _, err := db.Conn().Exec(backgroundTasksIndexesDDL + "\n" + llmFileHandlesIndexesDDL); err != nil {
		log.WithError(err).Warn("ensure background_tasks/llm_file_handles indexes failed; continuing")
	}
	if _, err := db.Conn().Exec(interactionsTablesDDL); err != nil {
		log.WithError(err).Warn("ensure v84 interactions tables failed; continuing")
	}
	if err := ensureV85InteractionColumns(db.Conn()); err != nil {
		log.WithError(err).Warn("ensure v85 interaction columns failed; continuing")
	}
	if _, err := db.Conn().Exec(interactionsIndexesDDL); err != nil {
		log.WithError(err).Warn("ensure v84 interactions indexes failed; continuing")
	}
	return nil
}

// canonicalTimestamp 是**全部 session_messages / iteration_history created_at 写点
// 的唯一出口**（时间表示铁律，2026-10-14）：一律经 `.Local()` 重投影再 Format ——
//   - host TZ 非 UTC：恒产出 "+08:00" 类**带偏移**形态 ⇒ 读侧 ParseTimestamp case 1
//     精确解析，绝不进入 case 2 的「Z 串按本地猜」歧义；
//   - host TZ = UTC：产出 "Z" 形态，但此时 time.Local ≡ UTC、case 2 的本地猜 ≡
//     字面 UTC —— **构造上无害**（错位只在「写 Z 串 & 读侧 local≠UTC」时发生，
//     本写法让该组合不可能出现）。
//
// ⛔ 不许任何写点绕过本函数直接 `ts.Format(time.RFC3339*)` 落这两张表
// （判据：TestIterationCreatedAt_CanonicalWriteAndRoundTrip + TestGetSyntheticPairRowsByTurn
// 双时区跑 —— 后者在规范化前于 TZ=Asia/Shanghai 必红，因为 UTC 时区的时间值会
// 被写成 "Z" 串、被读侧 +8h 猜错）。
func canonicalTimestamp(ts time.Time) string {
	return ts.Local().Format(time.RFC3339Nano)
}

// parseSQLiteTime parses a time string from SQLite into time.Time.
// Delegates to internal.ParseTimestamp which correctly handles timezone
// interpretation for values stored by the modernc.org/sqlite driver.
func parseSQLiteTime(s string) time.Time {
	return internal.ParseTimestamp(s)
}

// parseIterationTime parses **iteration_history.created_at ONLY** —— 表级形态
// 契约见 internal.ParseIterationTimestamp 长注释（⛔ 不得挪用于其他表：
// session_messages 的老裸串是本地墙钟，与本表语义**相反**）。
//
// 未知格式一律 ERROR + 零值（fail-safe）：下游 buildTurnSpans 跳过该行 /
// compactionIteration 回落 standalone 压缩标记行（信息不丢、绝不静默错位）。
//
// ⛔ 本表禁止对 created_at 做**字符串排序**：裸串形态混用本地偏移（见 ParseTimestamp
// 注释），DST 切换处字符串序可能与真实时间序相反。只允许解析成 time.Time 后比较。
var iterationParseErrCount atomic.Int64

func parseIterationTime(s string) time.Time {
	t, err := internal.ParseIterationTimestamp(s)
	if err != nil {
		// P2 2026-10-18：坏行批量存在时旧实现每行一条 ERROR ⇒ 历史读放大成日志风暴。
		// 保留前 3 条 + 每 100 条的汇总（带 count），仍可定位且不刷屏。
		n := iterationParseErrCount.Add(1)
		if n <= 3 || n%100 == 0 {
			log.WithFields(log.Fields{
				"table": "iteration_history", "created_at": s, "count": n,
			}).Error("created_at 无法解析 —— 按无时间戳处理；压缩锚点对该行将 fail-safe 回落")
		}
	}
	return t
}
