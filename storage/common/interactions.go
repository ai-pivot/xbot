package common

import (
	"errors"

	"xbot/protocol"
)

var (
	ErrAskNotFound        = errors.New("ask card not found")
	ErrAskAlreadyResolved = errors.New("ask card already resolved")
	ErrArtifactNotFound   = errors.New("artifact not found")
	ErrCommentNotFound    = errors.New("review comment not found")
	ErrArtifactTooLarge   = errors.New("artifact exceeds maximum allowed size")
	ErrInvalidArtifact    = errors.New("invalid artifact input")
)

// UpsertArtifactInput specifies parameters to create or version-bump an artifact.
type UpsertArtifactInput struct {
	Channel         string
	ChatID          string
	RootChannel     string
	RootChatID      string
	OriginAgent     string
	Slug            string
	Title           string
	Summary         string
	FileName        string
	MimeType        string
	Content         []byte
	SourcePath      string
	RequestFeedback bool
}

// InteractionStore is the backend-neutral interface for unified v6 interactions
// (AskCards, Multi-Type SessionArtifacts, and ReviewComments).
type InteractionStore interface {
	CreateAsk(card protocol.AskCard) (*protocol.AskCard, error)
	GetAsk(id string) (*protocol.AskCard, error)
	ListAsks(channel, chatID, status string, limit int) ([]protocol.AskCard, error)
	CountPendingAsks(channel, chatID string) (int, error)
	RespondAsk(id string, answer protocol.AskAnswer) (*protocol.AskCard, error)

	UpsertArtifact(in UpsertArtifactInput) (*protocol.SessionArtifact, error)
	GetArtifact(id string) (*protocol.SessionArtifact, error)
	ListArtifacts(channel, chatID string, limit int) ([]protocol.SessionArtifact, error)
	ListArtifactsWithSubAgents(rootChannel, rootChatID string, limit int) ([]protocol.SessionArtifact, error)
	ListArtifactRevisions(artifactID string) ([]protocol.ArtifactRevision, error)
	ResolveArtifactDiskPath(artifactID string, version int) (string, *protocol.SessionArtifact, error)
	UpdateArtifactReviewStatus(id, reviewStatus string) (*protocol.SessionArtifact, error)
	DeleteArtifact(id string) (*protocol.SessionArtifact, error)

	CreateReviewComment(c protocol.ReviewComment) (*protocol.ReviewComment, error)
	GetReviewComment(id string) (*protocol.ReviewComment, error)
	UpdateReviewComment(id string, body, status *string) (*protocol.ReviewComment, error)
	DeleteReviewComment(id string) (*protocol.ReviewComment, error)
	ListReviewComments(channel, chatID, targetType, targetID, status string) ([]protocol.ReviewComment, error)
	SubmitReviewComments(channel, chatID, targetType, targetID string, ids []string) (string, []protocol.ReviewComment, error)

	DeleteSessionInteractions(channel, chatID string) error
	ExpirePendingAsks(channel, chatID string) (int64, error)
	CopySessionArtifactsForFork(srcChannel, srcChatID, dstChannel, dstChatID string) error
}
