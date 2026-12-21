package common

const (
	MailboxStatusPending = "pending"
	MailboxStatusAcked   = "acked"
)

// MailboxItem is a persistent inter-agent or structured-receipt delivery item.
// Persisting outbound/inbound deliveries in agent_mailbox guarantees at-least-once
// delivery across busy/idle transitions and process restarts.
type MailboxItem struct {
	ID             int64
	Channel        string
	ChatID         string
	SenderID       string
	SenderName     string
	Kind           string
	CorrelationID  string
	IdempotencyKey string
	Priority       int
	Content        string
	MetadataJSON   string
	Status         string // pending | acked
	DeliverAfter   int64  // unix ms
	CreatedAt      int64  // unix ms
	UpdatedAt      int64  // unix ms
}

// MailboxDestination identifies a session with un-acked mailbox items.
type MailboxDestination struct {
	Channel       string
	ChatID        string
	NextDeliverAt int64
}

// MailboxStore persists inter-agent deliveries across busy/idle transitions and restarts.
type MailboxStore interface {
	EnqueueMailbox(item MailboxItem) (id int64, created bool, err error)
	ClaimReadyMailbox(channel, chatID string, nowMS int64, limit int) ([]MailboxItem, error)
	AckMailbox(ids []int64, nowMS int64) error
	PruneAckedMailbox(olderThanMS int64) (int64, error)
	ListPendingMailboxDestinations() ([]MailboxDestination, error)
}
