package config

import "time"

// Fixed timing constants from the v1 specification.
const (
	FSDebounce         = 500 * time.Millisecond
	HealthTimeout      = 10 * time.Second
	HealthInterval     = 200 * time.Millisecond
	StabilityWindow    = 300 * time.Millisecond
	ShutdownTimeout    = 2 * time.Second
	ProxyRetryTimeout  = 10 * time.Second
	ProxyRetryInterval = 200 * time.Millisecond
	WakeTimeout        = 30 * time.Second
	GreenBlueTimeout   = 30 * time.Second
)

// Config holds Gust runtime configuration.
type Config struct {
	ExecSetup       []string // All but the last -e command, run before the app starts.
	Exec            string   // The final -e command, supervised as the app.
	Before          []string
	After           []string
	AppPort         int
	HasAppPort      bool
	ProxyPort       int
	ProxyEnabled    bool
	NoWatch         bool
	NoCtl           bool
	SleepAfter      time.Duration
	GreenBlue       bool
	DrainTimeout    time.Duration
	CommentsEnabled bool
	SoundsEnabled   bool
	SelfDev         bool
	// CommentAnchorsLegacy disables value-based comment anchors and keeps the
	// older positional selectors. Zero value keeps the improved behaviour on.
	CommentAnchorsLegacy bool
	// CommentAnchorsTextLegacy keeps the earlier broad partial-text matching
	// when value-based anchors are on. Zero value uses the tighter hint-based
	// matching (unique id/attribute, then same-parent text).
	CommentAnchorsTextLegacy bool
	HealthPath               string
	Tailscale                bool
	Excludes                 []string
	ExcludeGlobs             []string
	Verbose                  bool
	Info                     bool
	Root                     string
}

// ExposurePort returns the browser-facing proxy port when available, otherwise the app port.
func (c Config) ExposurePort() int {
	if c.ProxyEnabled {
		return c.ProxyPort
	}
	return c.AppPort
}
