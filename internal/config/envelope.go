package config

// Envelope is the structured response every agent harness must produce.
type Envelope struct {
	Status    string        `json:"status"`
	Message   string        `json:"message"`
	Artifacts []ArtifactRef `json:"artifacts,omitempty"`
}

// ArtifactRef points at an artifact an agent produced.
type ArtifactRef struct {
	Type string `json:"type"` // "branch" | "diff" | "report"
	Ref  string `json:"ref"`
}

// Status constants — these five are the complete status universe.
const (
	StatusCompleted   = "COMPLETED"
	StatusFailed      = "FAILED"
	StatusNeedInfo    = "NEED_INFO"
	StatusTested      = "TESTED"
	StatusBugDetected = "BUG_DETECTED"
)

// KnownStatuses is the complete set of valid Envelope.Status values.
var KnownStatuses = []string{
	StatusCompleted,
	StatusFailed,
	StatusNeedInfo,
	StatusTested,
	StatusBugDetected,
}
