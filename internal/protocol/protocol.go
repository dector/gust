// Package protocol defines the JSON message contract for Gust's local control
// socket. It intentionally has no internal dependencies so both the server and
// client packages can import it.
package protocol

// Action identifies a control request.
type Action string

const (
	ActionRerun           Action = "rerun"
	ActionStatus          Action = "status"
	ActionPause           Action = "pause"
	ActionResume          Action = "resume"
	ActionLogs            Action = "logs"
	ActionCommentsWait    Action = "comments_wait"
	ActionCommentsWatch   Action = "comments_watch"
	ActionCommentsList    Action = "comments_list"
	ActionCommentsPending Action = "comments_pending"
	ActionCommentsSeen    Action = "comments_seen"
	ActionCommentsReply   Action = "comments_reply"
	ActionCommentsReview  Action = "comments_review"
	ActionCommentsDone    Action = "comments_done"
)

// Auto-reload states returned in Response.AutoReload.
const (
	AutoReloadActive   = "active"
	AutoReloadPaused   = "paused"
	AutoReloadDisabled = "disabled"
)

// Error codes returned in Response.Error.
const (
	ErrInvalidRequest      = "invalid_request"
	ErrShuttingDown        = "shutting_down"
	ErrAutoReloadDisabled  = "auto_reload_disabled"
	ErrNoFailureLogs       = "no_failure_logs"
	ErrCommentStore        = "comment_store_error"
	ErrCommentsDisabled    = "comments_disabled"
	ErrCommentNotFound     = "comment_not_found"
	ErrCommentInvalidState = "invalid_comment_state"
	ErrCommentTextRequired = "text_required"
)

// Request is a single control request sent over the socket.
type Request struct {
	Action Action `json:"action"`
	ID     string `json:"id,omitempty"`
	Text   string `json:"text,omitempty"`
	One    bool   `json:"one,omitempty"`
	// Peek reads a waiting batch without claiming its submitted comments.
	Peek bool `json:"peek,omitempty"`
	// Human records a comments_reply as a human reply instead of an agent one.
	Human bool `json:"human,omitempty"`
	// Filter restricts comments_list to these states; empty keeps the default
	// unfinished set.
	Filter []string `json:"filter,omitempty"`
	// Since is the watch cursor: comments_watch returns once a comment changes
	// after this updated_at value.
	Since int64 `json:"since,omitempty"`
}

// ExitSummary describes the most recent application process exit.
type ExitSummary struct {
	Code  int    `json:"code"`
	At    string `json:"at,omitempty"`
	Error bool   `json:"error"`
}

// Response is a single control response sent over the socket. Not every field
// applies to every action; unused fields are omitted.
type Response struct {
	OK           bool         `json:"ok"`
	Error        string       `json:"error,omitempty"`
	Root         string       `json:"root,omitempty"`
	TailscaleURL string       `json:"tailscale_url,omitempty"`
	Status       string       `json:"status,omitempty"`
	State        string       `json:"state,omitempty"`
	PID          int          `json:"pid,omitempty"`
	AppPort      int          `json:"app_port,omitempty"`
	ProxyPort    int          `json:"proxy_port,omitempty"`
	Version      int          `json:"version,omitempty"`
	AutoReload   string       `json:"auto_reload,omitempty"`
	LastExit     *ExitSummary `json:"last_exit,omitempty"`

	// Fields for the logs action.
	Code    int    `json:"code,omitempty"`
	At      string `json:"at,omitempty"`
	Phase   string `json:"phase,omitempty"`
	Command string `json:"command,omitempty"`
	Stdout  string `json:"stdout,omitempty"`
	Stderr  string `json:"stderr,omitempty"`

	// Fields for comment handoff actions.
	Batch    any   `json:"batch,omitempty"`
	Comments any   `json:"comments,omitempty"`
	Comment  any   `json:"comment,omitempty"`
	Cursor   int64 `json:"cursor,omitempty"`
}
