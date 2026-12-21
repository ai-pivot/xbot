package sqlite

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"xbot/protocol"
	"xbot/storage/common"
)

var (
	ErrAskNotFound        = common.ErrAskNotFound
	ErrAskAlreadyResolved = common.ErrAskAlreadyResolved
	ErrArtifactNotFound   = common.ErrArtifactNotFound
	ErrCommentNotFound    = common.ErrCommentNotFound
	ErrArtifactTooLarge   = common.ErrArtifactTooLarge
	ErrInvalidArtifact    = common.ErrInvalidArtifact
)

// UpsertArtifactInput aliases the backend-neutral artifact write payload.
type UpsertArtifactInput = common.UpsertArtifactInput

const (
	MaxArtifactTextBytes  int64 = 10 * 1024 * 1024  // 10 MB
	MaxArtifactImageBytes int64 = 25 * 1024 * 1024  // 25 MB
	MaxArtifactMediaBytes int64 = 100 * 1024 * 1024 // 100 MB
)

var safeSegmentRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// InteractionService manages the unified v6 interaction primitives:
//   - AskCard (ask_cards)
//   - SessionArtifact + ArtifactRevision (session_artifacts, artifact_revisions + disk files)
//   - ReviewComment (review_comments)
type InteractionService struct {
	db            *DB
	artifactsRoot string
}

// NewInteractionService creates an InteractionService backed by mainDB and a
// disk directory for real artifact files. If artifactsRoot is empty, it defaults
// to <dir(db.path)>/artifacts (or a temp dir for :memory: DBs).
func NewInteractionService(db *DB, artifactsRoot string) *InteractionService {
	root := strings.TrimSpace(artifactsRoot)
	if root == "" {
		if db != nil && db.path != "" && db.path != ":memory:" {
			root = filepath.Join(filepath.Dir(db.path), "artifacts")
		} else {
			root = filepath.Join(os.TempDir(), "xbot-artifacts-mem")
		}
	}
	return &InteractionService{
		db:            db,
		artifactsRoot: filepath.Clean(root),
	}
}

// ArtifactsRoot returns the normalized root directory where artifact files are stored.
func (s *InteractionService) ArtifactsRoot() string {
	return s.artifactsRoot
}

func newInteractionID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(b[:]))
}

func sanitizeArtifactSegment(in, fallback string) string {
	s := strings.TrimSpace(in)
	s = safeSegmentRe.ReplaceAllString(s, "_")
	s = strings.Trim(s, "._-")
	if s == "" || s == "." || s == ".." {
		return fallback
	}
	if len(s) > 96 {
		s = s[:96]
	}
	return s
}

func sanitizeSlug(in string) string {
	s := strings.ToLower(strings.TrimSpace(in))
	s = strings.TrimSuffix(s, filepath.Ext(s))
	s = safeSegmentRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "._-")
	if s == "" {
		return "artifact"
	}
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

// extractMarkdownHeading extracts the first ATX H1 heading (`# Title`) from
// leading Markdown bytes as a readable title fallback when the caller omitted
// title or passed only a bare date/file name.
func extractMarkdownHeading(head []byte) string {
	for _, line := range strings.Split(string(head), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "# ") {
			h := strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
			if len([]rune(h)) > 80 {
				h = string([]rune(h)[:80])
			}
			return h
		}
		// Stop once non-empty non-heading content starts.
		if !strings.HasPrefix(trimmed, "---") {
			break
		}
	}
	return ""
}

// ClassifyArtifactMimeAndKind determines the canonical MIME type and UI kind
// from fileName, optional explicit mimeType, and leading content bytes.
func ClassifyArtifactMimeAndKind(fileName, explicitMime string, head []byte) (mimeType, kind string) {
	ext := strings.ToLower(filepath.Ext(fileName))
	mt := strings.TrimSpace(strings.Split(explicitMime, ";")[0])
	if mt == "" {
		switch ext {
		case ".md", ".markdown":
			mt = "text/markdown"
		case ".html", ".htm":
			mt = "text/html"
		case ".svg":
			mt = "image/svg+xml"
		case ".png":
			mt = "image/png"
		case ".jpg", ".jpeg":
			mt = "image/jpeg"
		case ".webp":
			mt = "image/webp"
		case ".gif":
			mt = "image/gif"
		case ".csv":
			mt = "text/csv"
		case ".tsv":
			mt = "text/tab-separated-values"
		case ".pdf":
			mt = "application/pdf"
		case ".json":
			mt = "application/json"
		case ".yaml", ".yml":
			mt = "application/yaml"
		case ".mp3":
			mt = "audio/mpeg"
		case ".wav":
			mt = "audio/wav"
		case ".ogg":
			mt = "audio/ogg"
		case ".m4a":
			mt = "audio/mp4"
		case ".mp4":
			mt = "video/mp4"
		case ".webm":
			mt = "video/webm"
		case ".mov":
			mt = "video/quicktime"
		default:
			if ext != "" {
				if byExt := mime.TypeByExtension(ext); byExt != "" {
					mt = strings.TrimSpace(strings.Split(byExt, ";")[0])
				}
			}
		}
	}
	if mt == "" && len(head) > 0 {
		mt = strings.TrimSpace(strings.Split(http.DetectContentType(head), ";")[0])
	}
	if mt == "" {
		mt = "application/octet-stream"
	}

	switch {
	case ext == ".md" || ext == ".markdown" || mt == "text/markdown":
		return "text/markdown", "markdown"
	case ext == ".html" || ext == ".htm" || mt == "text/html":
		return "text/html", "html"
	case ext == ".svg" || mt == "image/svg+xml":
		return "image/svg+xml", "html"
	case strings.HasPrefix(mt, "image/"):
		return mt, "image"
	case ext == ".csv" || ext == ".tsv" || mt == "text/csv" || mt == "text/tab-separated-values":
		return mt, "csv"
	case ext == ".pdf" || mt == "application/pdf":
		return "application/pdf", "pdf"
	case strings.HasPrefix(mt, "audio/"):
		return mt, "audio"
	case strings.HasPrefix(mt, "video/"):
		return mt, "video"
	case isCodeExtension(ext) || mt == "application/json" || mt == "application/yaml" || strings.HasPrefix(mt, "text/"):
		return mt, "code"
	default:
		return mt, "binary"
	}
}

func isCodeExtension(ext string) bool {
	switch ext {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".py", ".rs", ".java",
		".c", ".cc", ".cpp", ".h", ".hpp", ".cs", ".rb", ".php", ".sh", ".bash", ".zsh",
		".sql", ".json", ".yaml", ".yml", ".toml", ".xml", ".css", ".scss", ".less",
		".txt", ".log", ".diff", ".patch", ".env", ".ini", ".conf", ".dockerfile", ".mk":
		return true
	default:
		return false
	}
}

func maxBytesForKind(kind string) int64 {
	switch kind {
	case "audio", "video":
		return MaxArtifactMediaBytes
	case "image", "pdf", "binary":
		return MaxArtifactImageBytes
	default:
		return MaxArtifactTextBytes
	}
}

// ---------------------------------------------------------------------------
// AskCard CRUD
// ---------------------------------------------------------------------------

// CreateAsk persists a new pending AskCard in the main DB (Rewind-immune).
func (s *InteractionService) CreateAsk(card protocol.AskCard) (*protocol.AskCard, error) {
	if strings.TrimSpace(card.Channel) == "" {
		card.Channel = "web"
	}
	if strings.TrimSpace(card.ChatID) == "" {
		return nil, fmt.Errorf("create ask: chat_id is required")
	}
	if strings.TrimSpace(card.Prompt) == "" && strings.TrimSpace(card.Title) == "" {
		return nil, fmt.Errorf("create ask: title or prompt is required")
	}
	if card.ID == "" {
		card.ID = newInteractionID("ask")
	}
	if card.Title == "" {
		card.Title = card.Prompt
	}
	if card.Mode == "" {
		if len(card.Options) > 0 {
			card.Mode = "single"
		} else {
			card.Mode = "confirm"
		}
	}
	if card.Severity == "" {
		card.Severity = "normal"
	}
	if card.Status == "" {
		card.Status = "pending"
	}
	if card.CreatedAtNS == 0 {
		card.CreatedAtNS = time.Now().UnixNano()
	}

	optsJSON, err := json.Marshal(card.Options)
	if err != nil {
		return nil, fmt.Errorf("marshal ask options: %w", err)
	}
	if string(optsJSON) == "null" {
		optsJSON = []byte("[]")
	}

	wm := s.db.writeMutex()
	wm.Lock()
	defer wm.Unlock()

	_, err = s.db.Conn().Exec(`
		INSERT INTO ask_cards
		(id, channel, chat_id, sender_id, title, prompt, mode, severity,
		 options_json, artifact_id, origin_session, origin_agent, correlation_id,
		 status, answer_json, created_at_ns, resolved_at_ns)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, 0)`,
		card.ID, card.Channel, card.ChatID, card.SenderID,
		card.Title, card.Prompt, card.Mode, card.Severity,
		string(optsJSON), card.ArtifactID, card.OriginSession, card.OriginAgent, card.CorrelationID,
		card.Status, card.CreatedAtNS,
	)
	if err != nil {
		return nil, fmt.Errorf("insert ask_card: %w", err)
	}
	out := card
	return &out, nil
}

// GetAsk retrieves a single AskCard by ID.
func (s *InteractionService) GetAsk(id string) (*protocol.AskCard, error) {
	row := s.db.Conn().QueryRow(`
		SELECT id, channel, chat_id, sender_id, title, prompt, mode, severity,
		       options_json, artifact_id, origin_session, origin_agent, correlation_id,
		       status, answer_json, created_at_ns, resolved_at_ns
		  FROM ask_cards WHERE id = ?`, id)
	card, err := scanAskCard(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAskNotFound
	}
	return card, err
}

// ListAsks queries AskCards filtered by optional channel/chatID and status.
// Passing empty channel/chatID returns global asks across all sessions.
func (s *InteractionService) ListAsks(channel, chatID, status string, limit int) ([]protocol.AskCard, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var conds []string
	var args []any
	if strings.TrimSpace(channel) != "" {
		conds = append(conds, "channel = ?")
		args = append(args, channel)
	}
	if strings.TrimSpace(chatID) != "" {
		conds = append(conds, "chat_id = ?")
		args = append(args, chatID)
	}
	if strings.TrimSpace(status) != "" && status != "all" {
		conds = append(conds, "status = ?")
		args = append(args, status)
	}
	q := `SELECT id, channel, chat_id, sender_id, title, prompt, mode, severity,
	             options_json, artifact_id, origin_session, origin_agent, correlation_id,
	             status, answer_json, created_at_ns, resolved_at_ns
	        FROM ask_cards`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY created_at_ns DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.Conn().Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("list ask_cards: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]protocol.AskCard, 0)
	for rows.Next() {
		card, err := scanAskCard(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *card)
	}
	return out, rows.Err()
}

// CountPendingAsks counts pending asks (globally if chatID == "", or per session).
func (s *InteractionService) CountPendingAsks(channel, chatID string) (int, error) {
	var n int
	var err error
	if strings.TrimSpace(chatID) == "" {
		err = s.db.Conn().QueryRow(`SELECT COUNT(*) FROM ask_cards WHERE status = 'pending'`).Scan(&n)
	} else {
		if strings.TrimSpace(channel) == "" {
			channel = "web"
		}
		err = s.db.Conn().QueryRow(
			`SELECT COUNT(*) FROM ask_cards WHERE channel = ? AND chat_id = ? AND status = 'pending'`,
			channel, chatID,
		).Scan(&n)
	}
	return n, err
}

// RespondAsk atomically transitions a pending AskCard to answered or dismissed.
func (s *InteractionService) RespondAsk(id string, answer protocol.AskAnswer) (*protocol.AskCard, error) {
	if answer.Action == "" {
		answer.Action = "confirm"
	}
	nextStatus := "answered"
	if answer.Action == "dismiss" {
		nextStatus = "dismissed"
	}
	ansJSON, err := json.Marshal(answer)
	if err != nil {
		return nil, fmt.Errorf("marshal ask answer: %w", err)
	}
	now := time.Now().UnixNano()

	wm := s.db.writeMutex()
	wm.Lock()
	defer wm.Unlock()

	res, err := s.db.Conn().Exec(`
		UPDATE ask_cards
		   SET status = ?, answer_json = ?, resolved_at_ns = ?
		 WHERE id = ? AND status = 'pending'`,
		nextStatus, string(ansJSON), now, id,
	)
	if err != nil {
		return nil, fmt.Errorf("respond ask_card: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		existing, getErr := s.GetAsk(id)
		if getErr != nil {
			return nil, getErr
		}
		return existing, ErrAskAlreadyResolved
	}
	return s.GetAsk(id)
}

func scanAskCard(scanner interface{ Scan(...any) error }) (*protocol.AskCard, error) {
	var c protocol.AskCard
	var optsJSON, ansJSON string
	err := scanner.Scan(
		&c.ID, &c.Channel, &c.ChatID, &c.SenderID,
		&c.Title, &c.Prompt, &c.Mode, &c.Severity,
		&optsJSON, &c.ArtifactID, &c.OriginSession, &c.OriginAgent, &c.CorrelationID,
		&c.Status, &ansJSON,
		&c.CreatedAtNS, &c.ResolvedAtNS,
	)
	if err != nil {
		return nil, err
	}
	if optsJSON != "" {
		_ = json.Unmarshal([]byte(optsJSON), &c.Options)
	}
	if ansJSON != "" {
		var ans protocol.AskAnswer
		if err := json.Unmarshal([]byte(ansJSON), &ans); err == nil {
			c.Answer = &ans
		}
	}
	return &c, nil
}

// ---------------------------------------------------------------------------
// SessionArtifact CRUD + Atomic Disk Storage
// ---------------------------------------------------------------------------

// UpsertArtifact writes the artifact file atomically to disk, archives any prior
// version into artifact_revisions, and upserts the SQLite metadata index.
func (s *InteractionService) UpsertArtifact(in UpsertArtifactInput) (*protocol.SessionArtifact, error) {
	if strings.TrimSpace(in.Channel) == "" {
		in.Channel = "web"
	}
	if strings.TrimSpace(in.ChatID) == "" {
		return nil, fmt.Errorf("%w: chat_id is required", ErrInvalidArtifact)
	}
	if len(in.Content) == 0 && strings.TrimSpace(in.SourcePath) == "" {
		return nil, fmt.Errorf("%w: content or source_path is required", ErrInvalidArtifact)
	}

	// Determine file name & extension.
	fileName := strings.TrimSpace(in.FileName)
	if fileName == "" && in.SourcePath != "" {
		fileName = filepath.Base(in.SourcePath)
	}
	if fileName == "" {
		base := sanitizeSlug(in.Slug)
		if base == "artifact" && strings.TrimSpace(in.Title) != "" {
			base = sanitizeSlug(in.Title)
		}
		fileName = base + ".md"
	}
	fileName = filepath.Base(fileName)
	ext := strings.ToLower(filepath.Ext(fileName))
	if ext == "" {
		ext = ".md"
		fileName += ext
	}

	slug := sanitizeSlug(in.Slug)
	if strings.TrimSpace(in.Slug) == "" {
		if sp := strings.TrimSpace(in.SourcePath); sp != "" {
			parent := filepath.Base(filepath.Dir(filepath.Clean(sp)))
			if parent != "" && parent != "." && parent != string(filepath.Separator) && parent != "tmp" {
				slug = sanitizeSlug(parent + "-" + strings.TrimSuffix(fileName, ext))
			} else {
				slug = sanitizeSlug(fileName)
			}
		} else {
			slug = sanitizeSlug(fileName)
		}
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = fileName
	}

	// Read head bytes to classify MIME/kind and check max size before writing.
	var srcReader io.Reader
	var srcCloser io.Closer
	var head []byte
	if strings.TrimSpace(in.SourcePath) != "" {
		f, err := os.Open(in.SourcePath)
		if err != nil {
			return nil, fmt.Errorf("open artifact source_path: %w", err)
		}
		srcCloser = f
		defer func() { _ = srcCloser.Close() }()
		headBuf := make([]byte, 512)
		n, rerr := f.Read(headBuf)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, fmt.Errorf("read source_path head: %w", rerr)
		}
		head = headBuf[:n]
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("rewind source_path: %w", err)
		}
		srcReader = f
	} else {
		if len(in.Content) > 512 {
			head = in.Content[:512]
		} else {
			head = in.Content
		}
		srcReader = bytes.NewReader(in.Content)
	}

	mimeType, kind := ClassifyArtifactMimeAndKind(fileName, in.MimeType, head)
	if kind == "markdown" && (title == "" || title == fileName) {
		if h1 := extractMarkdownHeading(head); h1 != "" {
			title = h1
		}
	}
	maxBytes := maxBytesForKind(kind)

	safeCh := sanitizeArtifactSegment(in.Channel, "web")
	safeChat := sanitizeArtifactSegment(in.ChatID, "session")
	sessionDir := filepath.Join(s.artifactsRoot, safeCh, safeChat)
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir artifact dir: %w", err)
	}

	relPath := filepath.ToSlash(filepath.Join(safeCh, safeChat, slug+ext))
	dstAbs, err := s.safeJoinRoot(relPath)
	if err != nil {
		return nil, err
	}

	// Stream into a temp file in the destination dir with size cap + sha256.
	tmpFile, err := os.CreateTemp(sessionDir, ".artifact-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("create temp artifact: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	limited := io.LimitReader(srcReader, maxBytes+1)
	written, copyErr := io.Copy(io.MultiWriter(tmpFile, hasher), limited)
	if copyErr != nil {
		_ = tmpFile.Close()
		return nil, fmt.Errorf("write temp artifact: %w", copyErr)
	}
	if written > maxBytes {
		_ = tmpFile.Close()
		return nil, fmt.Errorf("%w: %d > %d bytes", ErrArtifactTooLarge, written, maxBytes)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return nil, fmt.Errorf("sync temp artifact: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return nil, fmt.Errorf("close temp artifact: %w", err)
	}
	sumHex := hex.EncodeToString(hasher.Sum(nil))

	wm := s.db.writeMutex()
	wm.Lock()
	defer wm.Unlock()

	now := time.Now().UnixNano()
	var existingID, existingRel string
	var existingVer int
	var existingSize int64
	var existingSHA string
	var existingCreated int64
	qerr := s.db.Conn().QueryRow(`
		SELECT id, rel_path, version, size_bytes, sha256, created_at_ns
		  FROM session_artifacts
		 WHERE channel = ? AND chat_id = ? AND slug = ?`,
		in.Channel, in.ChatID, slug,
	).Scan(&existingID, &existingRel, &existingVer, &existingSize, &existingSHA, &existingCreated)

	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return nil, fmt.Errorf("lookup existing artifact: %w", qerr)
	}

	reviewStatus := "none"
	if in.RequestFeedback {
		reviewStatus = "waiting"
	}

	var artifactID string
	var version int

	if errors.Is(qerr, sql.ErrNoRows) {
		artifactID = newInteractionID("art")
		if err := os.Rename(tmpPath, dstAbs); err != nil {
			return nil, fmt.Errorf("atomic rename artifact: %w", err)
		}
		cleanupTmp = false

		rootCh := strings.TrimSpace(in.RootChannel)
		rootChat := strings.TrimSpace(in.RootChatID)
		if rootCh == "" {
			rootCh = in.Channel
		}
		if rootChat == "" {
			rootChat = in.ChatID
		}
		_, err = s.db.Conn().Exec(`
			INSERT INTO session_artifacts
			(id, channel, chat_id, root_channel, root_chat_id, origin_agent, slug, title, summary, file_name, rel_path,
			 mime_type, kind, size_bytes, sha256, version, request_feedback,
			 review_status, created_at_ns, updated_at_ns)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)`,
			artifactID, in.Channel, in.ChatID, rootCh, rootChat, strings.TrimSpace(in.OriginAgent), slug, title, in.Summary, fileName, relPath,
			mimeType, kind, written, sumHex, boolInt(in.RequestFeedback), reviewStatus, now, now,
		)
		if err != nil {
			return nil, fmt.Errorf("insert session_artifact: %w", err)
		}
	} else {
		// Archive current live file into .revisions/v<existingVer>_<slug><oldExt> before overwriting.
		artifactID = existingID
		version = existingVer + 1
		oldAbs, pathErr := s.safeJoinRoot(existingRel)
		if pathErr == nil {
			if _, statErr := os.Stat(oldAbs); statErr == nil {
				revDir := filepath.Join(sessionDir, ".revisions")
				if mkErr := os.MkdirAll(revDir, 0o755); mkErr == nil {
					oldExt := filepath.Ext(existingRel)
					revRel := filepath.ToSlash(filepath.Join(safeCh, safeChat, ".revisions", fmt.Sprintf("v%d_%s%s", existingVer, slug, oldExt)))
					if revAbs, rErr := s.safeJoinRoot(revRel); rErr == nil {
						if copyFileAtomic(oldAbs, revAbs) == nil {
							_, _ = s.db.Conn().Exec(`
								INSERT OR REPLACE INTO artifact_revisions
								(artifact_id, version, rel_path, size_bytes, sha256, created_at_ns)
								VALUES (?, ?, ?, ?, ?, ?)`,
								artifactID, existingVer, revRel, existingSize, existingSHA, existingCreated,
							)
						}
					}
				}
			}
		}

		if err := os.Rename(tmpPath, dstAbs); err != nil {
			return nil, fmt.Errorf("atomic replace artifact: %w", err)
		}
		cleanupTmp = false
		// If the artifact changed file extension (e.g. .md -> .html), remove the
		// stale live file at the old path now that it has been archived in .revisions/.
		if existingRel != "" && existingRel != relPath {
			if oldAbs, pErr := s.safeJoinRoot(existingRel); pErr == nil && oldAbs != dstAbs {
				_ = os.Remove(oldAbs)
			}
		}

		_, err = s.db.Conn().Exec(`
			UPDATE session_artifacts
			   SET title = ?, summary = ?, file_name = ?, rel_path = ?,
			       mime_type = ?, kind = ?, size_bytes = ?, sha256 = ?,
			       version = ?, request_feedback = ?, review_status = ?, updated_at_ns = ?
			 WHERE id = ?`,
			title, in.Summary, fileName, relPath,
			mimeType, kind, written, sumHex,
			version, boolInt(in.RequestFeedback), reviewStatus, now, artifactID,
		)
		if err != nil {
			return nil, fmt.Errorf("update session_artifact: %w", err)
		}
	}

	return s.GetArtifact(artifactID)
}

func copyFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".rev-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, dst)
}

func (s *InteractionService) safeJoinRoot(relPath string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(relPath))
	if filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, "..") {
		return "", fmt.Errorf("%w: unsafe artifact path %q", ErrInvalidArtifact, relPath)
	}
	abs := filepath.Clean(filepath.Join(s.artifactsRoot, cleaned))
	rootPrefix := s.artifactsRoot + string(filepath.Separator)
	if abs != s.artifactsRoot && !strings.HasPrefix(abs, rootPrefix) {
		return "", fmt.Errorf("%w: path escapes artifacts root", ErrInvalidArtifact)
	}
	return abs, nil
}

// GetArtifact fetches one artifact by ID including its live draft comment count.
func (s *InteractionService) GetArtifact(id string) (*protocol.SessionArtifact, error) {
	row := s.db.Conn().QueryRow(`
		SELECT a.id, a.channel, a.chat_id, a.root_channel, a.root_chat_id, a.origin_agent,
		       a.slug, a.title, a.summary, a.file_name, a.rel_path,
		       a.mime_type, a.kind, a.size_bytes, a.sha256, a.version, a.request_feedback,
		       a.review_status, a.created_at_ns, a.updated_at_ns,
		       COALESCE((SELECT COUNT(*) FROM review_comments c
		                  WHERE c.target_type = 'artifact' AND c.target_id = a.id AND c.status = 'draft'), 0)
		  FROM session_artifacts a
		 WHERE a.id = ?`, id)
	art, err := scanSessionArtifact(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrArtifactNotFound
	}
	return art, err
}

// ListArtifacts lists all artifacts for a session ordered by most recently updated.
func (s *InteractionService) ListArtifacts(channel, chatID string, limit int) ([]protocol.SessionArtifact, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var conds []string
	var args []any
	if strings.TrimSpace(channel) != "" {
		conds = append(conds, "a.channel = ?")
		args = append(args, channel)
	}
	if strings.TrimSpace(chatID) != "" {
		conds = append(conds, "a.chat_id = ?")
		args = append(args, chatID)
	}
	q := `
		SELECT a.id, a.channel, a.chat_id, a.root_channel, a.root_chat_id, a.origin_agent,
		       a.slug, a.title, a.summary, a.file_name, a.rel_path,
		       a.mime_type, a.kind, a.size_bytes, a.sha256, a.version, a.request_feedback,
		       a.review_status, a.created_at_ns, a.updated_at_ns,
		       COALESCE((SELECT COUNT(*) FROM review_comments c
		                  WHERE c.target_type = 'artifact' AND c.target_id = a.id AND c.status = 'draft'), 0)
		  FROM session_artifacts a`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY a.updated_at_ns DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.Conn().Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("list session_artifacts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]protocol.SessionArtifact, 0)
	for rows.Next() {
		art, err := scanSessionArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *art)
	}
	return out, rows.Err()
}

// ListArtifactRevisions returns all historical revisions + current version metadata.
func (s *InteractionService) ListArtifactRevisions(artifactID string) ([]protocol.ArtifactRevision, error) {
	art, err := s.GetArtifact(artifactID)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Conn().Query(`
		SELECT artifact_id, version, rel_path, size_bytes, sha256, created_at_ns
		  FROM artifact_revisions
		 WHERE artifact_id = ?
		 ORDER BY version ASC`, artifactID)
	if err != nil {
		return nil, fmt.Errorf("list artifact_revisions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	revs := make([]protocol.ArtifactRevision, 0)
	for rows.Next() {
		var r protocol.ArtifactRevision
		if err := rows.Scan(&r.ArtifactID, &r.Version, &r.RelPath, &r.SizeBytes, &r.SHA256, &r.CreatedAtNS); err != nil {
			return nil, err
		}
		revs = append(revs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	revs = append(revs, protocol.ArtifactRevision{
		ArtifactID:  art.ID,
		Version:     art.Version,
		RelPath:     art.RelPath,
		SizeBytes:   art.SizeBytes,
		SHA256:      art.SHA256,
		CreatedAtNS: art.UpdatedAtNS,
	})
	return revs, nil
}

// ResolveArtifactDiskPath resolves the safe absolute path for an artifact (or a
// specific historical version if version > 0 and version < current).
func (s *InteractionService) ResolveArtifactDiskPath(artifactID string, version int) (absPath string, art *protocol.SessionArtifact, err error) {
	art, err = s.GetArtifact(artifactID)
	if err != nil {
		return "", nil, err
	}
	rel := art.RelPath
	if version > 0 && version < art.Version {
		var revSize int64
		var revSHA string
		var revCreated int64
		if qerr := s.db.Conn().QueryRow(`
			SELECT rel_path, size_bytes, sha256, created_at_ns FROM artifact_revisions
			 WHERE artifact_id = ? AND version = ?`, artifactID, version,
		).Scan(&rel, &revSize, &revSHA, &revCreated); qerr != nil {
			if errors.Is(qerr, sql.ErrNoRows) {
				return "", nil, ErrArtifactNotFound
			}
			return "", nil, fmt.Errorf("lookup artifact revision: %w", qerr)
		}
		revCopy := *art
		revCopy.Version = version
		revCopy.RelPath = rel
		revCopy.SizeBytes = revSize
		revCopy.SHA256 = revSHA
		revCopy.UpdatedAtNS = revCreated
		revExt := filepath.Ext(rel)
		curExt := filepath.Ext(revCopy.FileName)
		if revExt != "" && !strings.EqualFold(revExt, curExt) {
			revCopy.FileName = strings.TrimSuffix(revCopy.FileName, curExt) + revExt
			revCopy.MimeType, revCopy.Kind = ClassifyArtifactMimeAndKind(revCopy.FileName, "", nil)
		}
		art = &revCopy
	}
	abs, err := s.safeJoinRoot(rel)
	if err != nil {
		return "", nil, err
	}
	return abs, art, nil
}

// UpdateArtifactReviewStatus updates review_status (e.g. "proceeded" / "commented").
func (s *InteractionService) UpdateArtifactReviewStatus(id, reviewStatus string) (*protocol.SessionArtifact, error) {
	wm := s.db.writeMutex()
	wm.Lock()
	defer wm.Unlock()

	res, err := s.db.Conn().Exec(`
		UPDATE session_artifacts
		   SET review_status = ?, updated_at_ns = ?
		 WHERE id = ?`, reviewStatus, time.Now().UnixNano(), id)
	if err != nil {
		return nil, fmt.Errorf("update artifact review_status: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrArtifactNotFound
	}
	return s.GetArtifact(id)
}

// DeleteArtifact deletes an artifact, its revisions, its review comments, and
// best-effort removes its backing disk files.
func (s *InteractionService) DeleteArtifact(id string) (*protocol.SessionArtifact, error) {
	wm := s.db.writeMutex()
	wm.Lock()
	defer wm.Unlock()

	art, err := s.GetArtifact(id)
	if err != nil {
		return nil, err
	}
	revs, _ := s.ListArtifactRevisions(id)

	tx, err := s.db.Conn().Begin()
	if err != nil {
		return nil, fmt.Errorf("begin delete artifact tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err = tx.Exec(`DELETE FROM review_comments WHERE target_type = 'artifact' AND target_id = ?`, id); err != nil {
		return nil, fmt.Errorf("delete artifact comments: %w", err)
	}
	if _, err = tx.Exec(`DELETE FROM artifact_revisions WHERE artifact_id = ?`, id); err != nil {
		return nil, fmt.Errorf("delete artifact revisions: %w", err)
	}
	if _, err = tx.Exec(`DELETE FROM session_artifacts WHERE id = ?`, id); err != nil {
		return nil, fmt.Errorf("delete session_artifact: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit delete artifact tx: %w", err)
	}

	for _, r := range revs {
		if abs, pErr := s.safeJoinRoot(r.RelPath); pErr == nil {
			_ = os.Remove(abs)
		}
	}
	return art, nil
}

func scanSessionArtifact(scanner interface{ Scan(...any) error }) (*protocol.SessionArtifact, error) {
	var a protocol.SessionArtifact
	var reqFeedback int
	err := scanner.Scan(
		&a.ID, &a.Channel, &a.ChatID, &a.RootChannel, &a.RootChatID, &a.OriginAgent,
		&a.Slug, &a.Title, &a.Summary, &a.FileName, &a.RelPath,
		&a.MimeType, &a.Kind, &a.SizeBytes, &a.SHA256, &a.Version, &reqFeedback,
		&a.ReviewStatus, &a.CreatedAtNS, &a.UpdatedAtNS, &a.DraftCommentCount,
	)
	if err != nil {
		return nil, err
	}
	a.RequestFeedback = reqFeedback != 0
	return &a, nil
}

// ListArtifactsWithSubAgents lists artifacts belonging directly to (rootChannel, rootChatID)
// PLUS artifacts created by its descendant sub-agents (tagged with root_channel/root_chat_id).
func (s *InteractionService) ListArtifactsWithSubAgents(rootChannel, rootChatID string, limit int) ([]protocol.SessionArtifact, error) {
	if strings.TrimSpace(rootChannel) == "" || strings.TrimSpace(rootChatID) == "" {
		return s.ListArtifacts(rootChannel, rootChatID, limit)
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	q := `
		SELECT a.id, a.channel, a.chat_id, a.root_channel, a.root_chat_id, a.origin_agent,
		       a.slug, a.title, a.summary, a.file_name, a.rel_path,
		       a.mime_type, a.kind, a.size_bytes, a.sha256, a.version, a.request_feedback,
		       a.review_status, a.created_at_ns, a.updated_at_ns,
		       COALESCE((SELECT COUNT(*) FROM review_comments c
		                  WHERE c.target_type = 'artifact' AND c.target_id = a.id AND c.status = 'draft'), 0)
		  FROM session_artifacts a
		 WHERE (a.channel = ? AND a.chat_id = ?)
		    OR (a.root_channel = ? AND a.root_chat_id = ?)
		 ORDER BY a.updated_at_ns DESC LIMIT ?`
	rows, err := s.db.Conn().Query(q, rootChannel, rootChatID, rootChannel, rootChatID, limit)
	if err != nil {
		return nil, fmt.Errorf("list session_artifacts with subagents: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]protocol.SessionArtifact, 0)
	for rows.Next() {
		art, err := scanSessionArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *art)
	}
	return out, rows.Err()
}

// DeleteSessionInteractions removes all ask_cards, session_artifacts (and disk files),
// artifact_revisions, and review_comments owned by (channel, chatID) and its sub-agents.
func (s *InteractionService) DeleteSessionInteractions(channel, chatID string) error {
	if s == nil || s.db == nil || strings.TrimSpace(chatID) == "" {
		return nil
	}
	if strings.TrimSpace(channel) == "" {
		channel = "web"
	}
	wm := s.db.writeMutex()
	wm.Lock()
	defer wm.Unlock()

	var pathsToRemove []string
	if rows, err := s.db.Conn().Query(`
		SELECT id, rel_path FROM session_artifacts
		 WHERE (channel = ? AND chat_id = ?) OR (root_channel = ? AND root_chat_id = ?)`,
		channel, chatID, channel, chatID,
	); err == nil {
		var artIDs []string
		for rows.Next() {
			var id, rel string
			if rows.Scan(&id, &rel) == nil {
				artIDs = append(artIDs, id)
				pathsToRemove = append(pathsToRemove, rel)
			}
		}
		_ = rows.Close()
		for _, id := range artIDs {
			if rrows, rerr := s.db.Conn().Query(`SELECT rel_path FROM artifact_revisions WHERE artifact_id = ?`, id); rerr == nil {
				for rrows.Next() {
					var r string
					if rrows.Scan(&r) == nil {
						pathsToRemove = append(pathsToRemove, r)
					}
				}
				_ = rrows.Close()
			}
		}
	}

	tx, err := s.db.Conn().Begin()
	if err != nil {
		return fmt.Errorf("begin delete session interactions: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	_, _ = tx.Exec(`DELETE FROM ask_cards WHERE channel = ? AND chat_id = ?`, channel, chatID)
	_, _ = tx.Exec(`DELETE FROM review_comments WHERE channel = ? AND chat_id = ?`, channel, chatID)
	_, _ = tx.Exec(`DELETE FROM artifact_revisions WHERE artifact_id IN (
		SELECT id FROM session_artifacts
		 WHERE (channel = ? AND chat_id = ?) OR (root_channel = ? AND root_chat_id = ?)
	)`, channel, chatID, channel, chatID)
	_, _ = tx.Exec(`DELETE FROM session_artifacts
		 WHERE (channel = ? AND chat_id = ?) OR (root_channel = ? AND root_chat_id = ?)`,
		channel, chatID, channel, chatID)
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete session interactions: %w", err)
	}

	for _, rel := range pathsToRemove {
		if abs, pErr := s.safeJoinRoot(rel); pErr == nil {
			_ = os.Remove(abs)
		}
	}
	return nil
}

// ExpirePendingAsks marks all pending ask_cards for (channel, chatID) as expired
// (used on session Rewind / branch switch so stale questions never linger).
func (s *InteractionService) ExpirePendingAsks(channel, chatID string) (int64, error) {
	if s == nil || s.db == nil || strings.TrimSpace(chatID) == "" {
		return 0, nil
	}
	if strings.TrimSpace(channel) == "" {
		channel = "web"
	}
	wm := s.db.writeMutex()
	wm.Lock()
	defer wm.Unlock()
	res, err := s.db.Conn().Exec(`
		UPDATE ask_cards SET status = 'expired', resolved_at_ns = ?
		 WHERE channel = ? AND chat_id = ? AND status = 'pending'`,
		time.Now().UnixNano(), channel, chatID,
	)
	if err != nil {
		return 0, fmt.Errorf("expire pending asks: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// CopySessionArtifactsForFork clones artifact files & metadata from source session
// into the forked session so historical TurnArtifactCards remain openable instead
// of showing "deleted".
func (s *InteractionService) CopySessionArtifactsForFork(srcChannel, srcChatID, dstChannel, dstChatID string) error {
	if s == nil || s.db == nil || srcChatID == "" || dstChatID == "" {
		return nil
	}
	arts, err := s.ListArtifacts(srcChannel, srcChatID, 200)
	if err != nil || len(arts) == 0 {
		return err
	}
	for _, art := range arts {
		abs, _, rerr := s.ResolveArtifactDiskPath(art.ID, 0)
		if rerr != nil {
			continue
		}
		_, _ = s.UpsertArtifact(UpsertArtifactInput{
			Channel:         dstChannel,
			ChatID:          dstChatID,
			RootChannel:     dstChannel,
			RootChatID:      dstChatID,
			OriginAgent:     art.OriginAgent,
			Slug:            art.Slug,
			Title:           art.Title,
			Summary:         art.Summary,
			FileName:        art.FileName,
			MimeType:        art.MimeType,
			SourcePath:      abs,
			RequestFeedback: false, // forked copy is read-only reference, not awaiting approval again
		})
	}
	return nil
}

// ---------------------------------------------------------------------------
// Unified ReviewComments CRUD (Artifacts + Code Review Diffs)
// ---------------------------------------------------------------------------

// CreateReviewComment creates a new draft inline comment on an artifact or code diff.
func (s *InteractionService) CreateReviewComment(c protocol.ReviewComment) (*protocol.ReviewComment, error) {
	if strings.TrimSpace(c.Channel) == "" {
		c.Channel = "web"
	}
	if strings.TrimSpace(c.ChatID) == "" || strings.TrimSpace(c.TargetType) == "" || strings.TrimSpace(c.TargetID) == "" {
		return nil, fmt.Errorf("create review comment: chat_id, target_type, target_id are required")
	}
	if c.TargetType != "artifact" && c.TargetType != "code_diff" {
		return nil, fmt.Errorf("invalid target_type %q", c.TargetType)
	}
	if strings.TrimSpace(c.Body) == "" {
		return nil, fmt.Errorf("create review comment: body is required")
	}
	if c.ID == "" {
		c.ID = newInteractionID("cmt")
	}
	if c.AnchorType == "" {
		c.AnchorType = "document"
	}
	if len(c.Anchor) == 0 {
		c.Anchor = json.RawMessage(`{}`)
	}
	if c.Status == "" {
		c.Status = "draft"
	}
	now := time.Now().UnixNano()
	if c.CreatedAtNS == 0 {
		c.CreatedAtNS = now
	}
	c.UpdatedAtNS = now

	wm := s.db.writeMutex()
	wm.Lock()
	defer wm.Unlock()

	_, err := s.db.Conn().Exec(`
		INSERT INTO review_comments
		(id, channel, chat_id, target_type, target_id, target_version, file_path,
		 anchor_type, anchor_json, body, status, batch_id, created_at_ns, updated_at_ns)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.Channel, c.ChatID, c.TargetType, c.TargetID, c.TargetVersion, c.FilePath,
		c.AnchorType, string(c.Anchor), c.Body, c.Status, c.BatchID, c.CreatedAtNS, c.UpdatedAtNS,
	)
	if err != nil {
		return nil, fmt.Errorf("insert review_comment: %w", err)
	}
	out := c
	return &out, nil
}

// GetReviewComment fetches a single comment by ID.
func (s *InteractionService) GetReviewComment(id string) (*protocol.ReviewComment, error) {
	row := s.db.Conn().QueryRow(`
		SELECT id, channel, chat_id, target_type, target_id, target_version, file_path,
		       anchor_type, anchor_json, body, status, batch_id, created_at_ns, updated_at_ns
		  FROM review_comments WHERE id = ?`, id)
	c, err := scanReviewComment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCommentNotFound
	}
	return c, err
}

// UpdateReviewComment updates body and/or status of a comment.
func (s *InteractionService) UpdateReviewComment(id string, body, status *string) (*protocol.ReviewComment, error) {
	existing, err := s.GetReviewComment(id)
	if err != nil {
		return nil, err
	}
	nextBody := existing.Body
	if body != nil {
		if strings.TrimSpace(*body) == "" {
			return nil, fmt.Errorf("review comment body cannot be empty")
		}
		nextBody = *body
	}
	nextStatus := existing.Status
	if status != nil && strings.TrimSpace(*status) != "" {
		nextStatus = strings.TrimSpace(*status)
	}

	wm := s.db.writeMutex()
	wm.Lock()
	defer wm.Unlock()

	_, err = s.db.Conn().Exec(`
		UPDATE review_comments
		   SET body = ?, status = ?, updated_at_ns = ?
		 WHERE id = ?`, nextBody, nextStatus, time.Now().UnixNano(), id)
	if err != nil {
		return nil, fmt.Errorf("update review_comment: %w", err)
	}
	return s.GetReviewComment(id)
}

// DeleteReviewComment deletes a comment by ID and returns the deleted record.
func (s *InteractionService) DeleteReviewComment(id string) (*protocol.ReviewComment, error) {
	existing, err := s.GetReviewComment(id)
	if err != nil {
		return nil, err
	}
	wm := s.db.writeMutex()
	wm.Lock()
	defer wm.Unlock()

	if _, err := s.db.Conn().Exec(`DELETE FROM review_comments WHERE id = ?`, id); err != nil {
		return nil, fmt.Errorf("delete review_comment: %w", err)
	}
	return existing, nil
}

// ListReviewComments lists comments filtered by session, target_type, target_id, status.
func (s *InteractionService) ListReviewComments(channel, chatID, targetType, targetID, status string) ([]protocol.ReviewComment, error) {
	var conds []string
	var args []any
	if strings.TrimSpace(channel) != "" {
		conds = append(conds, "channel = ?")
		args = append(args, channel)
	}
	if strings.TrimSpace(chatID) != "" {
		conds = append(conds, "chat_id = ?")
		args = append(args, chatID)
	}
	if strings.TrimSpace(targetType) != "" {
		conds = append(conds, "target_type = ?")
		args = append(args, targetType)
	}
	if strings.TrimSpace(targetID) != "" {
		conds = append(conds, "target_id = ?")
		args = append(args, targetID)
	}
	if strings.TrimSpace(status) != "" && status != "all" {
		conds = append(conds, "status = ?")
		args = append(args, status)
	}

	q := `SELECT id, channel, chat_id, target_type, target_id, target_version, file_path,
	             anchor_type, anchor_json, body, status, batch_id, created_at_ns, updated_at_ns
	        FROM review_comments`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY file_path ASC, created_at_ns ASC"

	rows, err := s.db.Conn().Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("list review_comments: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]protocol.ReviewComment, 0)
	for rows.Next() {
		c, err := scanReviewComment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// SubmitReviewComments atomically transitions matching draft comments to
// "submitted" under a shared batchID and returns the submitted rows in order.
func (s *InteractionService) SubmitReviewComments(channel, chatID, targetType, targetID string, ids []string) (string, []protocol.ReviewComment, error) {
	if strings.TrimSpace(channel) == "" {
		channel = "web"
	}
	wm := s.db.writeMutex()
	wm.Lock()
	defer wm.Unlock()

	var conds []string
	var args []any
	conds = append(conds, "channel = ?", "chat_id = ?", "status = 'draft'")
	args = append(args, channel, chatID)

	if strings.TrimSpace(targetType) != "" {
		conds = append(conds, "target_type = ?")
		args = append(args, targetType)
	}
	if strings.TrimSpace(targetID) != "" {
		conds = append(conds, "target_id = ?")
		args = append(args, targetID)
	}
	if len(ids) > 0 {
		placeholders := make([]string, len(ids))
		for i, id := range ids {
			placeholders[i] = "?"
			args = append(args, id)
		}
		conds = append(conds, "id IN ("+strings.Join(placeholders, ",")+")")
	}

	qSelect := `SELECT id, channel, chat_id, target_type, target_id, target_version, file_path,
	                   anchor_type, anchor_json, body, status, batch_id, created_at_ns, updated_at_ns
	              FROM review_comments WHERE ` + strings.Join(conds, " AND ") + `
	             ORDER BY file_path ASC, created_at_ns ASC`

	rows, err := s.db.Conn().Query(qSelect, args...)
	if err != nil {
		return "", nil, fmt.Errorf("select draft review_comments: %w", err)
	}
	var comments []protocol.ReviewComment
	for rows.Next() {
		c, err := scanReviewComment(rows)
		if err != nil {
			_ = rows.Close()
			return "", nil, err
		}
		comments = append(comments, *c)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	if len(comments) == 0 {
		return "", nil, nil
	}

	batchID := newInteractionID("batch")
	now := time.Now().UnixNano()
	idPlaceholders := make([]string, len(comments))
	updArgs := make([]any, 0, len(comments)+2)
	updArgs = append(updArgs, batchID, now)
	for i := range comments {
		idPlaceholders[i] = "?"
		updArgs = append(updArgs, comments[i].ID)
		comments[i].Status = "submitted"
		comments[i].BatchID = batchID
		comments[i].UpdatedAtNS = now
	}
	_, err = s.db.Conn().Exec(
		`UPDATE review_comments SET status = 'submitted', batch_id = ?, updated_at_ns = ? WHERE id IN (`+strings.Join(idPlaceholders, ",")+`)`,
		updArgs...,
	)
	if err != nil {
		return "", nil, fmt.Errorf("mark review_comments submitted: %w", err)
	}
	return batchID, comments, nil
}

func scanReviewComment(scanner interface{ Scan(...any) error }) (*protocol.ReviewComment, error) {
	var c protocol.ReviewComment
	var anchorStr string
	err := scanner.Scan(
		&c.ID, &c.Channel, &c.ChatID, &c.TargetType, &c.TargetID, &c.TargetVersion, &c.FilePath,
		&c.AnchorType, &anchorStr, &c.Body, &c.Status, &c.BatchID, &c.CreatedAtNS, &c.UpdatedAtNS,
	)
	if err != nil {
		return nil, err
	}
	if anchorStr == "" {
		anchorStr = "{}"
	}
	c.Anchor = json.RawMessage(anchorStr)
	return &c, nil
}
