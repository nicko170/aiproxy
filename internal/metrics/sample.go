package metrics

// Sample is one completed request, ready to persist. Plain data: the metrics
// package depends on neither the proxy nor the account registry.
type Sample struct {
	StartedAt  int64 // unix ms
	DurationMS int64
	TTFBMS     int64
	WaitMS     int64

	AccountID     string
	Provider      string
	Model         string
	UpstreamModel string
	SessionID     string
	Endpoint      string

	Status   int
	Outcome  string
	Stream   bool
	Attempts int
	Rotated  bool

	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64

	// CostMicros is nil when the model has no known price, so an unpriced model
	// records NULL rather than a plausible wrong number.
	CostMicros *int64
}

// QuotaSample is one observation of an account's quota window.
type QuotaSample struct {
	At          int64 // unix ms
	AccountID   string
	Bucket      string
	Utilization float64
	ResetsAt    int64
}

// SessionInfo is what a client session told us about itself: where it runs and
// what it is working on. Every field but SessionID and SeenAt is optional, and
// an empty value never overwrites a known one.
type SessionInfo struct {
	SessionID string
	SeenAt    int64 // unix ms

	Project       string // host/owner/repo, else git root, else cwd
	ProjectName   string // owner/repo, else base name
	Cwd           string
	GitRoot       string
	Branch        string
	Remote        string // host/owner/repo
	DeviceID      string
	ClientVersion string
}
