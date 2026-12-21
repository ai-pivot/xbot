package pg

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"xbot/protocol"
	"xbot/storage/common"
	"xbot/storage/sqlite"
)

var pgSafeSegmentRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

type interactionStore struct {
	pool          *pgxpool.Pool
	artifactsRoot string
}

func newInteractionStore(pool *pgxpool.Pool, artifactsRoot string) *interactionStore {
	root := strings.TrimSpace(artifactsRoot)
	if root == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			root = filepath.Join(home, ".xbot", "artifacts")
		} else {
			root = filepath.Join(os.TempDir(), "xbot-pg-artifacts")
		}
	}
	return &interactionStore{
		pool:          pool,
		artifactsRoot: filepath.Clean(root),
	}
}

func pgNewInteractionID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(b[:]))
}

func pgSanitizeSegment(in, fallback string) string {
	s := strings.TrimSpace(in)
	s = pgSafeSegmentRe.ReplaceAllString(s, "_")
	s = strings.Trim(s, "._-")
	if s == "" || s == "." || s == ".." {
		return fallback
	}
	if len(s) > 96 {
		s = s[:96]
	}
	return s
}

func pgSanitizeSlug(in string) string {
	s := strings.ToLower(strings.TrimSpace(in))
	s = strings.TrimSuffix(s, filepath.Ext(s))
	s = pgSafeSegmentRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "._-")
	if s == "" {
		return "artifact"
	}
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

func (s *interactionStore) safeJoinRoot(relPath string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(relPath))
	if filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, "..") {
		return "", fmt.Errorf("%w: unsafe artifact path %q", common.ErrInvalidArtifact, relPath)
	}
	abs := filepath.Clean(filepath.Join(s.artifactsRoot, cleaned))
	rootPrefix := s.artifactsRoot + string(filepath.Separator)
	if abs != s.artifactsRoot && !strings.HasPrefix(abs, rootPrefix) {
		return "", fmt.Errorf("%w: path escapes artifacts root", common.ErrInvalidArtifact)
	}
	return abs, nil
}

func pgMaxBytesForKind(kind string) int64 {
	switch kind {
	case "audio", "video":
		return sqlite.MaxArtifactMediaBytes
	case "image", "pdf", "binary":
		return sqlite.MaxArtifactImageBytes
	default:
		return sqlite.MaxArtifactTextBytes
	}
}

// ---------------------------------------------------------------------------
// AskCard CRUD
// ---------------------------------------------------------------------------

func (s *interactionStore) CreateAsk(card protocol.AskCard) (*protocol.AskCard, error) {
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
		card.ID = pgNewInteractionID("ask")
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
	_, err = s.pool.Exec(context.Background(), `
		INSERT INTO ask_cards
		(id, channel, chat_id, sender_id, title, prompt, mode, severity,
		 options_json, artifact_id, origin_session, origin_agent, correlation_id,
		 status, answer_json, created_at_ns, resolved_at_ns)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,'',$15,0)`,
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

func pgScanAskCard(row pgx.Row) (*protocol.AskCard, error) {
	var c protocol.AskCard
	var optsJSON, ansJSON string
	err := row.Scan(
		&c.ID, &c.Channel, &c.ChatID, &c.SenderID,
		&c.Title, &c.Prompt, &c.Mode, &c.Severity,
		&optsJSON, &c.ArtifactID, &c.OriginSession, &c.OriginAgent, &c.CorrelationID,
		&c.Status, &ansJSON, &c.CreatedAtNS, &c.ResolvedAtNS,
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

func (s *interactionStore) GetAsk(id string) (*protocol.AskCard, error) {
	row := s.pool.QueryRow(context.Background(), `
		SELECT id, channel, chat_id, sender_id, title, prompt, mode, severity,
		       options_json, artifact_id, origin_session, origin_agent, correlation_id,
		       status, answer_json, created_at_ns, resolved_at_ns
		  FROM ask_cards WHERE id = $1`, id)
	card, err := pgScanAskCard(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, common.ErrAskNotFound
	}
	return card, err
}

func (s *interactionStore) ListAsks(channel, chatID, status string, limit int) ([]protocol.AskCard, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var conds []string
	var args []any
	addCond := func(col string, val any) {
		args = append(args, val)
		conds = append(conds, fmt.Sprintf("%s = $%d", col, len(args)))
	}
	if strings.TrimSpace(channel) != "" {
		addCond("channel", channel)
	}
	if strings.TrimSpace(chatID) != "" {
		addCond("chat_id", chatID)
	}
	if strings.TrimSpace(status) != "" && status != "all" {
		addCond("status", status)
	}
	q := `SELECT id, channel, chat_id, sender_id, title, prompt, mode, severity,
	             options_json, artifact_id, origin_session, origin_agent, correlation_id,
	             status, answer_json, created_at_ns, resolved_at_ns
	        FROM ask_cards`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, limit)
	q += fmt.Sprintf(" ORDER BY created_at_ns DESC LIMIT $%d", len(args))

	rows, err := s.pool.Query(context.Background(), q, args...)
	if err != nil {
		return nil, fmt.Errorf("list ask_cards: %w", err)
	}
	defer rows.Close()

	out := make([]protocol.AskCard, 0)
	for rows.Next() {
		card, err := pgScanAskCard(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *card)
	}
	return out, rows.Err()
}

func (s *interactionStore) CountPendingAsks(channel, chatID string) (int, error) {
	var n int
	var err error
	if strings.TrimSpace(chatID) == "" {
		err = s.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM ask_cards WHERE status = 'pending'`).Scan(&n)
	} else {
		if strings.TrimSpace(channel) == "" {
			channel = "web"
		}
		err = s.pool.QueryRow(context.Background(),
			`SELECT COUNT(*) FROM ask_cards WHERE channel = $1 AND chat_id = $2 AND status = 'pending'`,
			channel, chatID,
		).Scan(&n)
	}
	return n, err
}

func (s *interactionStore) RespondAsk(id string, answer protocol.AskAnswer) (*protocol.AskCard, error) {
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
	res, err := s.pool.Exec(context.Background(), `
		UPDATE ask_cards
		   SET status = $1, answer_json = $2, resolved_at_ns = $3
		 WHERE id = $4 AND status = 'pending'`,
		nextStatus, string(ansJSON), time.Now().UnixNano(), id,
	)
	if err != nil {
		return nil, fmt.Errorf("respond ask_card: %w", err)
	}
	if res.RowsAffected() == 0 {
		existing, getErr := s.GetAsk(id)
		if getErr != nil {
			return nil, getErr
		}
		return existing, common.ErrAskAlreadyResolved
	}
	return s.GetAsk(id)
}

// ---------------------------------------------------------------------------
// SessionArtifact CRUD
// ---------------------------------------------------------------------------

func (s *interactionStore) UpsertArtifact(in common.UpsertArtifactInput) (*protocol.SessionArtifact, error) {
	if strings.TrimSpace(in.Channel) == "" {
		in.Channel = "web"
	}
	if strings.TrimSpace(in.ChatID) == "" {
		return nil, fmt.Errorf("%w: chat_id is required", common.ErrInvalidArtifact)
	}
	if len(in.Content) == 0 && strings.TrimSpace(in.SourcePath) == "" {
		return nil, fmt.Errorf("%w: content or source_path is required", common.ErrInvalidArtifact)
	}

	fileName := strings.TrimSpace(in.FileName)
	if fileName == "" && in.SourcePath != "" {
		fileName = filepath.Base(in.SourcePath)
	}
	if fileName == "" {
		base := pgSanitizeSlug(in.Slug)
		if base == "artifact" && strings.TrimSpace(in.Title) != "" {
			base = pgSanitizeSlug(in.Title)
		}
		fileName = base + ".md"
	}
	fileName = filepath.Base(fileName)
	ext := strings.ToLower(filepath.Ext(fileName))
	if ext == "" {
		ext = ".md"
		fileName += ext
	}
	slug := pgSanitizeSlug(in.Slug)
	if strings.TrimSpace(in.Slug) == "" {
		slug = pgSanitizeSlug(fileName)
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = fileName
	}

	var srcReader io.Reader
	var head []byte
	if strings.TrimSpace(in.SourcePath) != "" {
		f, err := os.Open(in.SourcePath)
		if err != nil {
			return nil, fmt.Errorf("open artifact source_path: %w", err)
		}
		defer func() { _ = f.Close() }()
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

	mimeType, kind := sqlite.ClassifyArtifactMimeAndKind(fileName, in.MimeType, head)
	maxBytes := pgMaxBytesForKind(kind)

	safeCh := pgSanitizeSegment(in.Channel, "web")
	safeChat := pgSanitizeSegment(in.ChatID, "session")
	sessionDir := filepath.Join(s.artifactsRoot, safeCh, safeChat)
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir artifact dir: %w", err)
	}

	relPath := filepath.ToSlash(filepath.Join(safeCh, safeChat, slug+ext))
	dstAbs, err := s.safeJoinRoot(relPath)
	if err != nil {
		return nil, err
	}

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
	written, copyErr := io.Copy(io.MultiWriter(tmpFile, hasher), io.LimitReader(srcReader, maxBytes+1))
	if copyErr != nil {
		_ = tmpFile.Close()
		return nil, fmt.Errorf("write temp artifact: %w", copyErr)
	}
	if written > maxBytes {
		_ = tmpFile.Close()
		return nil, fmt.Errorf("%w: %d > %d bytes", common.ErrArtifactTooLarge, written, maxBytes)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return nil, err
	}
	if err := tmpFile.Close(); err != nil {
		return nil, err
	}
	sumHex := hex.EncodeToString(hasher.Sum(nil))

	ctx := context.Background()
	now := time.Now().UnixNano()
	var existingID, existingRel, existingSHA string
	var existingVer int
	var existingSize, existingCreated int64
	qerr := s.pool.QueryRow(ctx, `
		SELECT id, rel_path, version, size_bytes, sha256, created_at_ns
		  FROM session_artifacts
		 WHERE channel = $1 AND chat_id = $2 AND slug = $3`,
		in.Channel, in.ChatID, slug,
	).Scan(&existingID, &existingRel, &existingVer, &existingSize, &existingSHA, &existingCreated)
	if qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
		return nil, fmt.Errorf("lookup existing artifact: %w", qerr)
	}

	reviewStatus := "none"
	if in.RequestFeedback {
		reviewStatus = "waiting"
	}
	reqFB := 0
	if in.RequestFeedback {
		reqFB = 1
	}

	var artifactID string
	if errors.Is(qerr, pgx.ErrNoRows) {
		artifactID = pgNewInteractionID("art")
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
		_, err = s.pool.Exec(ctx, `
			INSERT INTO session_artifacts
			(id, channel, chat_id, root_channel, root_chat_id, origin_agent, slug, title, summary, file_name, rel_path,
			 mime_type, kind, size_bytes, sha256, version, request_feedback, review_status, created_at_ns, updated_at_ns)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,1,$16,$17,$18,$19)`,
			artifactID, in.Channel, in.ChatID, rootCh, rootChat, strings.TrimSpace(in.OriginAgent),
			slug, title, in.Summary, fileName, relPath, mimeType, kind, written, sumHex, reqFB, reviewStatus, now, now,
		)
		if err != nil {
			return nil, fmt.Errorf("insert session_artifact: %w", err)
		}
	} else {
		artifactID = existingID
		version := existingVer + 1
		if oldAbs, pErr := s.safeJoinRoot(existingRel); pErr == nil {
			if _, statErr := os.Stat(oldAbs); statErr == nil {
				revDir := filepath.Join(sessionDir, ".revisions")
				if os.MkdirAll(revDir, 0o755) == nil {
					oldExt := filepath.Ext(existingRel)
					revRel := filepath.ToSlash(filepath.Join(safeCh, safeChat, ".revisions", fmt.Sprintf("v%d_%s%s", existingVer, slug, oldExt)))
					if revAbs, rErr := s.safeJoinRoot(revRel); rErr == nil {
						if data, rerr := os.ReadFile(oldAbs); rerr == nil && os.WriteFile(revAbs, data, 0o644) == nil {
							_, _ = s.pool.Exec(ctx, `
								INSERT INTO artifact_revisions (artifact_id, version, rel_path, size_bytes, sha256, created_at_ns)
								VALUES ($1,$2,$3,$4,$5,$6)
								ON CONFLICT (artifact_id, version) DO UPDATE
								  SET rel_path = EXCLUDED.rel_path, size_bytes = EXCLUDED.size_bytes,
								      sha256 = EXCLUDED.sha256, created_at_ns = EXCLUDED.created_at_ns`,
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
		if existingRel != "" && existingRel != relPath {
			if oldAbs, pErr := s.safeJoinRoot(existingRel); pErr == nil && oldAbs != dstAbs {
				_ = os.Remove(oldAbs)
			}
		}
		_, err = s.pool.Exec(ctx, `
			UPDATE session_artifacts
			   SET title=$1, summary=$2, file_name=$3, rel_path=$4,
			       mime_type=$5, kind=$6, size_bytes=$7, sha256=$8,
			       version=$9, request_feedback=$10, review_status=$11, updated_at_ns=$12
			 WHERE id=$13`,
			title, in.Summary, fileName, relPath, mimeType, kind, written, sumHex, version, reqFB, reviewStatus, now, artifactID,
		)
		if err != nil {
			return nil, fmt.Errorf("update session_artifact: %w", err)
		}
	}
	return s.GetArtifact(artifactID)
}

func pgScanArtifact(row pgx.Row) (*protocol.SessionArtifact, error) {
	var a protocol.SessionArtifact
	var reqFB int
	err := row.Scan(
		&a.ID, &a.Channel, &a.ChatID, &a.RootChannel, &a.RootChatID, &a.OriginAgent,
		&a.Slug, &a.Title, &a.Summary, &a.FileName, &a.RelPath,
		&a.MimeType, &a.Kind, &a.SizeBytes, &a.SHA256, &a.Version, &reqFB,
		&a.ReviewStatus, &a.CreatedAtNS, &a.UpdatedAtNS, &a.DraftCommentCount,
	)
	if err != nil {
		return nil, err
	}
	a.RequestFeedback = reqFB != 0
	return &a, nil
}

func (s *interactionStore) GetArtifact(id string) (*protocol.SessionArtifact, error) {
	row := s.pool.QueryRow(context.Background(), `
		SELECT a.id, a.channel, a.chat_id, a.root_channel, a.root_chat_id, a.origin_agent,
		       a.slug, a.title, a.summary, a.file_name, a.rel_path,
		       a.mime_type, a.kind, a.size_bytes, a.sha256, a.version, a.request_feedback,
		       a.review_status, a.created_at_ns, a.updated_at_ns,
		       COALESCE((SELECT COUNT(*) FROM review_comments c
		                  WHERE c.target_type = 'artifact' AND c.target_id = a.id AND c.status = 'draft'), 0)
		  FROM session_artifacts a
		 WHERE a.id = $1`, id)
	art, err := pgScanArtifact(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, common.ErrArtifactNotFound
	}
	return art, err
}

func (s *interactionStore) ListArtifacts(channel, chatID string, limit int) ([]protocol.SessionArtifact, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var conds []string
	var args []any
	if strings.TrimSpace(channel) != "" {
		args = append(args, channel)
		conds = append(conds, fmt.Sprintf("a.channel = $%d", len(args)))
	}
	if strings.TrimSpace(chatID) != "" {
		args = append(args, chatID)
		conds = append(conds, fmt.Sprintf("a.chat_id = $%d", len(args)))
	}
	q := `SELECT a.id, a.channel, a.chat_id, a.root_channel, a.root_chat_id, a.origin_agent,
	             a.slug, a.title, a.summary, a.file_name, a.rel_path,
	             a.mime_type, a.kind, a.size_bytes, a.sha256, a.version, a.request_feedback,
	             a.review_status, a.created_at_ns, a.updated_at_ns,
	             COALESCE((SELECT COUNT(*) FROM review_comments c
	                        WHERE c.target_type = 'artifact' AND c.target_id = a.id AND c.status = 'draft'), 0)
	        FROM session_artifacts a`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, limit)
	q += fmt.Sprintf(" ORDER BY a.updated_at_ns DESC LIMIT $%d", len(args))
	rows, err := s.pool.Query(context.Background(), q, args...)
	if err != nil {
		return nil, fmt.Errorf("list session_artifacts: %w", err)
	}
	defer rows.Close()
	out := make([]protocol.SessionArtifact, 0)
	for rows.Next() {
		art, err := pgScanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *art)
	}
	return out, rows.Err()
}

func (s *interactionStore) ListArtifactsWithSubAgents(rootChannel, rootChatID string, limit int) ([]protocol.SessionArtifact, error) {
	if strings.TrimSpace(rootChannel) == "" || strings.TrimSpace(rootChatID) == "" {
		return s.ListArtifacts(rootChannel, rootChatID, limit)
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.pool.Query(context.Background(), `
		SELECT a.id, a.channel, a.chat_id, a.root_channel, a.root_chat_id, a.origin_agent,
		       a.slug, a.title, a.summary, a.file_name, a.rel_path,
		       a.mime_type, a.kind, a.size_bytes, a.sha256, a.version, a.request_feedback,
		       a.review_status, a.created_at_ns, a.updated_at_ns,
		       COALESCE((SELECT COUNT(*) FROM review_comments c
		                  WHERE c.target_type = 'artifact' AND c.target_id = a.id AND c.status = 'draft'), 0)
		  FROM session_artifacts a
		 WHERE (a.channel = $1 AND a.chat_id = $2)
		    OR (a.root_channel = $1 AND a.root_chat_id = $2)
		 ORDER BY a.updated_at_ns DESC LIMIT $3`, rootChannel, rootChatID, limit)
	if err != nil {
		return nil, fmt.Errorf("list session_artifacts with subagents: %w", err)
	}
	defer rows.Close()
	out := make([]protocol.SessionArtifact, 0)
	for rows.Next() {
		art, err := pgScanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *art)
	}
	return out, rows.Err()
}

func (s *interactionStore) ListArtifactRevisions(artifactID string) ([]protocol.ArtifactRevision, error) {
	art, err := s.GetArtifact(artifactID)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(context.Background(), `
		SELECT artifact_id, version, rel_path, size_bytes, sha256, created_at_ns
		  FROM artifact_revisions WHERE artifact_id = $1 ORDER BY version ASC`, artifactID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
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

func (s *interactionStore) ResolveArtifactDiskPath(artifactID string, version int) (string, *protocol.SessionArtifact, error) {
	art, err := s.GetArtifact(artifactID)
	if err != nil {
		return "", nil, err
	}
	rel := art.RelPath
	if version > 0 && version < art.Version {
		var revSize, revCreated int64
		var revSHA string
		err := s.pool.QueryRow(context.Background(), `
			SELECT rel_path, size_bytes, sha256, created_at_ns
			  FROM artifact_revisions WHERE artifact_id = $1 AND version = $2`,
			artifactID, version,
		).Scan(&rel, &revSize, &revSHA, &revCreated)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return "", nil, common.ErrArtifactNotFound
			}
			return "", nil, err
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
			revCopy.MimeType, revCopy.Kind = sqlite.ClassifyArtifactMimeAndKind(revCopy.FileName, "", nil)
		}
		art = &revCopy
	}
	abs, err := s.safeJoinRoot(rel)
	if err != nil {
		return "", nil, err
	}
	return abs, art, nil
}

func (s *interactionStore) UpdateArtifactReviewStatus(id, reviewStatus string) (*protocol.SessionArtifact, error) {
	res, err := s.pool.Exec(context.Background(),
		`UPDATE session_artifacts SET review_status = $1, updated_at_ns = $2 WHERE id = $3`,
		reviewStatus, time.Now().UnixNano(), id,
	)
	if err != nil {
		return nil, err
	}
	if res.RowsAffected() == 0 {
		return nil, common.ErrArtifactNotFound
	}
	return s.GetArtifact(id)
}

func (s *interactionStore) DeleteArtifact(id string) (*protocol.SessionArtifact, error) {
	art, err := s.GetArtifact(id)
	if err != nil {
		return nil, err
	}
	revs, _ := s.ListArtifactRevisions(id)
	ctx := context.Background()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM review_comments WHERE target_type = 'artifact' AND target_id = $1`, id); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM artifact_revisions WHERE artifact_id = $1`, id); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM session_artifacts WHERE id = $1`, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	for _, r := range revs {
		if abs, pErr := s.safeJoinRoot(r.RelPath); pErr == nil {
			_ = os.Remove(abs)
		}
	}
	return art, nil
}

// ---------------------------------------------------------------------------
// ReviewComments CRUD
// ---------------------------------------------------------------------------

func pgScanComment(row pgx.Row) (*protocol.ReviewComment, error) {
	var c protocol.ReviewComment
	var anchorStr string
	err := row.Scan(
		&c.ID, &c.Channel, &c.ChatID, &c.TargetType, &c.TargetID, &c.TargetVersion,
		&c.FilePath, &c.AnchorType, &anchorStr, &c.Body, &c.Status, &c.BatchID,
		&c.CreatedAtNS, &c.UpdatedAtNS,
	)
	if err != nil {
		return nil, err
	}
	c.Anchor = json.RawMessage(anchorStr)
	return &c, nil
}

func (s *interactionStore) CreateReviewComment(c protocol.ReviewComment) (*protocol.ReviewComment, error) {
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
		c.ID = pgNewInteractionID("cmt")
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
	_, err := s.pool.Exec(context.Background(), `
		INSERT INTO review_comments
		(id, channel, chat_id, target_type, target_id, target_version, file_path,
		 anchor_type, anchor_json, body, status, batch_id, created_at_ns, updated_at_ns)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		c.ID, c.Channel, c.ChatID, c.TargetType, c.TargetID, c.TargetVersion, c.FilePath,
		c.AnchorType, string(c.Anchor), c.Body, c.Status, c.BatchID, c.CreatedAtNS, c.UpdatedAtNS,
	)
	if err != nil {
		return nil, err
	}
	out := c
	return &out, nil
}

func (s *interactionStore) GetReviewComment(id string) (*protocol.ReviewComment, error) {
	row := s.pool.QueryRow(context.Background(), `
		SELECT id, channel, chat_id, target_type, target_id, target_version, file_path,
		       anchor_type, anchor_json, body, status, batch_id, created_at_ns, updated_at_ns
		  FROM review_comments WHERE id = $1`, id)
	c, err := pgScanComment(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, common.ErrCommentNotFound
	}
	return c, err
}

func (s *interactionStore) UpdateReviewComment(id string, body, status *string) (*protocol.ReviewComment, error) {
	existing, err := s.GetReviewComment(id)
	if err != nil {
		return nil, err
	}
	nextBody := existing.Body
	if body != nil {
		nextBody = *body
	}
	nextStatus := existing.Status
	if status != nil && strings.TrimSpace(*status) != "" {
		nextStatus = strings.TrimSpace(*status)
	}
	_, err = s.pool.Exec(context.Background(),
		`UPDATE review_comments SET body=$1, status=$2, updated_at_ns=$3 WHERE id=$4`,
		nextBody, nextStatus, time.Now().UnixNano(), id,
	)
	if err != nil {
		return nil, err
	}
	return s.GetReviewComment(id)
}

func (s *interactionStore) DeleteReviewComment(id string) (*protocol.ReviewComment, error) {
	existing, err := s.GetReviewComment(id)
	if err != nil {
		return nil, err
	}
	_, err = s.pool.Exec(context.Background(), `DELETE FROM review_comments WHERE id = $1`, id)
	if err != nil {
		return nil, err
	}
	return existing, nil
}

func (s *interactionStore) ListReviewComments(channel, chatID, targetType, targetID, status string) ([]protocol.ReviewComment, error) {
	var conds []string
	var args []any
	addCond := func(col, val string) {
		if strings.TrimSpace(val) != "" && val != "all" {
			args = append(args, val)
			conds = append(conds, fmt.Sprintf("%s = $%d", col, len(args)))
		}
	}
	addCond("channel", channel)
	addCond("chat_id", chatID)
	addCond("target_type", targetType)
	addCond("target_id", targetID)
	addCond("status", status)
	q := `SELECT id, channel, chat_id, target_type, target_id, target_version, file_path,
	             anchor_type, anchor_json, body, status, batch_id, created_at_ns, updated_at_ns
	        FROM review_comments`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY created_at_ns ASC"
	rows, err := s.pool.Query(context.Background(), q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]protocol.ReviewComment, 0)
	for rows.Next() {
		c, err := pgScanComment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (s *interactionStore) SubmitReviewComments(channel, chatID, targetType, targetID string, ids []string) (string, []protocol.ReviewComment, error) {
	if strings.TrimSpace(channel) == "" {
		channel = "web"
	}
	batchID := pgNewInteractionID("batch")
	now := time.Now().UnixNano()
	ctx := context.Background()

	var conds []string
	var args []any
	args = append(args, batchID, now, channel, chatID)
	conds = append(conds, "channel = $3", "chat_id = $4", "status = 'draft'")
	if strings.TrimSpace(targetType) != "" {
		args = append(args, targetType)
		conds = append(conds, fmt.Sprintf("target_type = $%d", len(args)))
	}
	if strings.TrimSpace(targetID) != "" {
		args = append(args, targetID)
		conds = append(conds, fmt.Sprintf("target_id = $%d", len(args)))
	}
	if len(ids) > 0 {
		var ph []string
		for _, id := range ids {
			args = append(args, id)
			ph = append(ph, fmt.Sprintf("$%d", len(args)))
		}
		conds = append(conds, "id IN ("+strings.Join(ph, ",")+")")
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE review_comments SET status = 'submitted', batch_id = $1, updated_at_ns = $2 WHERE `+strings.Join(conds, " AND "),
		args...,
	)
	if err != nil {
		return "", nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, channel, chat_id, target_type, target_id, target_version, file_path,
		       anchor_type, anchor_json, body, status, batch_id, created_at_ns, updated_at_ns
		  FROM review_comments WHERE batch_id = $1 ORDER BY created_at_ns ASC`, batchID)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	out := make([]protocol.ReviewComment, 0)
	for rows.Next() {
		c, err := pgScanComment(rows)
		if err != nil {
			return "", nil, err
		}
		out = append(out, *c)
	}
	return batchID, out, rows.Err()
}

// ---------------------------------------------------------------------------
// Lifecycle Cascade Helpers
// ---------------------------------------------------------------------------

func (s *interactionStore) DeleteSessionInteractions(channel, chatID string) error {
	if strings.TrimSpace(chatID) == "" {
		return nil
	}
	if strings.TrimSpace(channel) == "" {
		channel = "web"
	}
	ctx := context.Background()
	var pathsToRemove []string
	if rows, err := s.pool.Query(ctx, `
		SELECT rel_path FROM session_artifacts
		 WHERE (channel=$1 AND chat_id=$2) OR (root_channel=$1 AND root_chat_id=$2)`, channel, chatID); err == nil {
		for rows.Next() {
			var rel string
			if rows.Scan(&rel) == nil {
				pathsToRemove = append(pathsToRemove, rel)
			}
		}
		rows.Close()
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, _ = tx.Exec(ctx, `DELETE FROM ask_cards WHERE channel=$1 AND chat_id=$2`, channel, chatID)
	_, _ = tx.Exec(ctx, `DELETE FROM review_comments WHERE channel=$1 AND chat_id=$2`, channel, chatID)
	_, _ = tx.Exec(ctx, `DELETE FROM artifact_revisions WHERE artifact_id IN (
		SELECT id FROM session_artifacts WHERE (channel=$1 AND chat_id=$2) OR (root_channel=$1 AND root_chat_id=$2)
	)`, channel, chatID)
	_, _ = tx.Exec(ctx, `DELETE FROM session_artifacts WHERE (channel=$1 AND chat_id=$2) OR (root_channel=$1 AND root_chat_id=$2)`, channel, chatID)
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	for _, rel := range pathsToRemove {
		if abs, pErr := s.safeJoinRoot(rel); pErr == nil {
			_ = os.Remove(abs)
		}
	}
	return nil
}

func (s *interactionStore) ExpirePendingAsks(channel, chatID string) (int64, error) {
	if strings.TrimSpace(chatID) == "" {
		return 0, nil
	}
	if strings.TrimSpace(channel) == "" {
		channel = "web"
	}
	res, err := s.pool.Exec(context.Background(), `
		UPDATE ask_cards SET status='expired', resolved_at_ns=$1
		 WHERE channel=$2 AND chat_id=$3 AND status='pending'`,
		time.Now().UnixNano(), channel, chatID,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected(), nil
}

func (s *interactionStore) CopySessionArtifactsForFork(srcChannel, srcChatID, dstChannel, dstChatID string) error {
	if srcChatID == "" || dstChatID == "" {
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
		_, _ = s.UpsertArtifact(common.UpsertArtifactInput{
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
			RequestFeedback: false,
		})
	}
	return nil
}

var _ common.InteractionStore = (*interactionStore)(nil)
