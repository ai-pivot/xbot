package sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// LLMFileService implements common.LLMFileStore on SQLite for Provider Files API caching.
type LLMFileService struct {
	sqliteDB *DB
	db       *sql.DB
}

// NewLLMFileServiceFromDB binds to *DB.
func NewLLMFileServiceFromDB(db *DB) *LLMFileService {
	if db == nil {
		return &LLMFileService{}
	}
	return &LLMFileService{sqliteDB: db, db: db.Conn()}
}

func (s *LLMFileService) conn() *sql.DB {
	if s == nil {
		return nil
	}
	if s.sqliteDB != nil {
		if c := s.sqliteDB.Conn(); c != nil {
			return c
		}
	}
	return s.db
}

func (s *LLMFileService) writeLock() func() {
	if s != nil && s.sqliteDB != nil {
		mu := s.sqliteDB.writeMutex()
		mu.Lock()
		return mu.Unlock
	}
	return func() {}
}

func (s *LLMFileService) GetLLMFileHandle(provider, subID, sha256 string, nowUnix int64) (*LLMFileHandle, error) {
	conn := s.conn()
	if s == nil || conn == nil {
		return nil, nil
	}
	var h LLMFileHandle
	err := conn.QueryRow(`
		SELECT provider, subscription_id, sha256, file_id, file_uri, mime_type, size_bytes, expires_at, created_at
		  FROM llm_file_handles
		 WHERE provider = ? AND subscription_id = ? AND sha256 = ?`,
		provider, subID, sha256,
	).Scan(&h.Provider, &h.SubscriptionID, &h.SHA256, &h.FileID, &h.FileURI, &h.MIMEType, &h.SizeBytes, &h.ExpiresAt, &h.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get llm file handle: %w", err)
	}
	if h.ExpiresAt > 0 && nowUnix > 0 && h.ExpiresAt <= nowUnix {
		return nil, nil
	}
	return &h, nil
}

func (s *LLMFileService) PutLLMFileHandle(h LLMFileHandle) error {
	conn := s.conn()
	if s == nil || conn == nil {
		return nil
	}
	if h.CreatedAt == 0 {
		h.CreatedAt = time.Now().Unix()
	}
	defer s.writeLock()()
	_, err := conn.Exec(`
		INSERT INTO llm_file_handles (
			provider, subscription_id, sha256, file_id, file_uri, mime_type, size_bytes, expires_at, created_at
		) VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(provider, subscription_id, sha256) DO UPDATE SET
			file_id=excluded.file_id,
			file_uri=excluded.file_uri,
			mime_type=excluded.mime_type,
			size_bytes=excluded.size_bytes,
			expires_at=excluded.expires_at,
			created_at=excluded.created_at`,
		h.Provider, h.SubscriptionID, h.SHA256, h.FileID, h.FileURI, h.MIMEType, h.SizeBytes, h.ExpiresAt, h.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("put llm file handle: %w", err)
	}
	return nil
}

func (s *LLMFileService) DeleteLLMFileHandle(provider, subID, sha256 string) error {
	conn := s.conn()
	if s == nil || conn == nil {
		return nil
	}
	defer s.writeLock()()
	_, err := conn.Exec(`
		DELETE FROM llm_file_handles
		 WHERE provider = ? AND subscription_id = ? AND sha256 = ?`,
		provider, subID, sha256,
	)
	if err != nil {
		return fmt.Errorf("delete llm file handle: %w", err)
	}
	return nil
}

func (s *LLMFileService) PruneExpiredLLMFileHandles(nowUnix int64) error {
	conn := s.conn()
	if s == nil || conn == nil {
		return nil
	}
	defer s.writeLock()()
	_, err := conn.Exec(`
		DELETE FROM llm_file_handles
		 WHERE expires_at > 0 AND expires_at <= ?`,
		nowUnix,
	)
	if err != nil {
		return fmt.Errorf("prune llm file handles: %w", err)
	}
	return nil
}

var _ LLMFileStore = (*LLMFileService)(nil)
