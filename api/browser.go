package api

type BrowserEventType string

const (
	BrowserEventRun    BrowserEventType = "run"
	BrowserEventCancel BrowserEventType = "cancel"
)

// BrowserRunID is unique per specific browser sandbox
type BrowserRunID uint64

type BrowserEvent struct {
	Type      BrowserEventType `json:"type"`
	ID        BrowserRunID     `json:"id,omitempty"`
	TimeoutMS int64            `json:"timeout_ms,omitempty"` // separate field so that messages can be timed out over single HTTP connection
	RunRequest
}

type BrowserResult struct {
	ID BrowserRunID `json:"id"`
	RunResponse
}
