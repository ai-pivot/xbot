package pg

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type llmFileStore struct {
	pool *pgxpool.Pool
}

func newLLMFileStore(pool *pgxpool.Pool) *llmFileStore {
	return &llmFileStore{pool: pool}
}

func (s *llmFileStore) GetLLMFileHandle(provider, subID, sha256 string, nowUnix int64) (*LLMFileHandle, error) {
	var h LLMFileHandle
	err := s.pool.QueryRow(context.Background(), `
		SELECT provider, subscription_id, sha256, file_id, file_uri, mime_type, size_bytes, expires_at, created_at
		  FROM llm_file_handles
		 WHERE provider = $1 AND subscription_id = $2 AND sha256 = $3`,
		provider, subID, sha256,
	).Scan(&h.Provider, &h.SubscriptionID, &h.SHA256, &h.FileID, &h.FileURI, &h.MIMEType, &h.SizeBytes, &h.ExpiresAt, &h.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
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

func (s *llmFileStore) PutLLMFileHandle(h LLMFileHandle) error {
	if h.CreatedAt == 0 {
		h.CreatedAt = time.Now().Unix()
	}
	_, err := s.pool.Exec(context.Background(), `
		INSERT INTO llm_file_handles (
			provider, subscription_id, sha256, file_id, file_uri, mime_type, size_bytes, expires_at, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		ON CONFLICT (provider, subscription_id, sha256) DO UPDATE SET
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

func (s *llmFileStore) DeleteLLMFileHandle(provider, subID, sha256 string) error {
	_, err := s.pool.Exec(context.Background(), `
		DELETE FROM llm_file_handles
		 WHERE provider = $1 AND subscription_id = $2 AND sha256 = $3`,
		provider, subID, sha256,
	)
	if err != nil {
		return fmt.Errorf("delete llm file handle: %w", err)
	}
	return nil
}

func (s *llmFileStore) PruneExpiredLLMFileHandles(nowUnix int64) error {
	_, err := s.pool.Exec(context.Background(), `
		DELETE FROM llm_file_handles
		 WHERE expires_at > 0 AND expires_at <= $1`,
		nowUnix,
	)
	if err != nil {
		return fmt.Errorf("prune llm file handles: %w", err)
	}
	return nil
}

var _ LLMFileStore = (*llmFileStore)(nil)
