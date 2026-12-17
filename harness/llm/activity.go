package llm

import "time"

const (
	ActivityModelFailure      = "model_failure"
	ActivityFastUnsupported   = "fast_unsupported"
	ActivitySubscriptionUsage = "subscription_usage"
	// ActivityModelVersionRewrite records a child start whose saved model was
	// a superseded version rewritten to the newest one at start time (Job 4,
	// DESIGN section 4-a). The settings file itself is never rewritten.
	ActivityModelVersionRewrite = "model_version_rewrite"
	// ActivityModelVersionOld records a child start that kept a superseded
	// model version because the setting is "all" (Job 4, DESIGN section 5).
	ActivityModelVersionOld = "model_version_old"
	// A configured role cannot currently be used by a newly started lead.
	ActivityChildModelUnavailable = "child_model_unavailable"
)

// ActivityRecord contains timing and runtime metadata, never commands, file
// contents, provider credentials, or tool arguments. Missing fields in older
// histories remain unknown.
type ActivityRecord struct {
	Kind         string
	ID           string              `json:",omitzero"`
	StartedAt    time.Time           `json:",omitzero"`
	EndedAt      time.Time           `json:",omitzero"`
	RetryAt      time.Time           `json:",omitzero"`
	Revision     string              `json:",omitzero"`
	Modified     bool                `json:",omitzero"`
	Provider     string              `json:",omitzero"`
	Model        string              `json:",omitzero"`
	Effort       string              `json:",omitzero"`
	Template     string              `json:",omitzero"`
	Layer        string              `json:",omitzero"` // child_start: role group at start, independent of provider
	QueueOrder   uint64              `json:",omitzero"` // child_queued: order within the Session tree
	Tool         string              `json:",omitzero"`
	Reason       string              `json:",omitzero"`
	Usage        *Usage              `json:",omitzero"`
	RequestUsage *RequestUsage       `json:",omitzero"`
	Subscription []SubscriptionUsage `json:",omitzero"`
	Fast         *bool               `json:",omitzero"`
	Redaction    *ContextRedaction   `json:",omitzero"`
	// VersionRewrite / VersionOld carry the Job 4 section 4-a/5 details: which
	// setting supplied the model, the original and newest IDs, and the effort
	// and fast before and after a rewrite. Handle is the child's start
	// Operation ID, filled in where it becomes known.
	VersionRewrite *ModelVersionRewrite `json:",omitzero"`
	VersionOld     *ModelVersionOld     `json:",omitzero"`
}

// ModelVersionRewrite is ActivityModelVersionRewrite's payload. Source names
// the setting that supplied the superseded model: "role worker", "template
// worker-high", "inherited", or "role worker (lead)" for a worker bound below
// a lead.
type ModelVersionRewrite struct {
	Source      string `json:"source"`
	Handle      string `json:",omitzero"` // child start Operation ID (handle)
	Provider    string `json:",omitzero"`
	FromModel   string `json:"from_model"`
	ToModel     string `json:"to_model"`
	FromEffort  string `json:",omitzero"`
	ToEffort    string `json:",omitzero"`
	FromFast    *bool  `json:",omitzero"`
	ToFast      *bool  `json:",omitzero"`
	Template    string `json:",omitzero"` // start template name, when known
	UsedModel   string `json:",omitzero"` // final model actually used
	LatestModel string `json:",omitzero"`
}

// ModelVersionOld is ActivityModelVersionOld's payload: a child started on a
// superseded version under the "all" setting.
type ModelVersionOld struct {
	Handle      string `json:",omitzero"` // child start Operation ID (handle)
	Source      string `json:",omitzero"`
	Provider    string `json:",omitzero"`
	UsedModel   string `json:"used_model"`
	LatestModel string `json:"latest_model"`
	Template    string `json:",omitzero"`
}

// RequestUsage holds counters whose presence is known independently. Input is
// the total input; Uncached is populated only when the provider sends it.
type RequestUsage struct {
	Input, Read, Write, Uncached, Output *int64 `json:",omitzero"`
}

// SubscriptionUsage is an account allowance snapshot. Percent and reset are
// provider fields; they do not describe token usage or billed cost.
type SubscriptionUsage struct {
	Window, Status         string    `json:",omitzero"`
	UsedPercent            *float64  `json:",omitzero"`
	WindowMinutes          *int64    `json:",omitzero"`
	ResetsAt               time.Time `json:",omitzero"`
	PercentFromClaudeUsage bool      `json:",omitzero"` // /usage, independent of rate_limit_event status
}

// ContextRedaction measures public payload bytes, excluding provider replay
// metadata and framing. It never contains the payload itself.
type ContextRedaction struct {
	Reason      string `json:"reason"`
	CallID      string `json:"call_id,omitzero"`
	BeforeBytes int64  `json:"before_bytes"`
	AfterBytes  int64  `json:"after_bytes"`
}
