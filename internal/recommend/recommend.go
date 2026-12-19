// Package recommend defines the recommendation contract. Recommendations are
// produced by deterministic code and are the only interface between Buzzsaw
// core and any consumer: a human, an issue tracker, a dashboard or an optional
// agent. docs/recommendation-schema.json is the published JSON Schema.
package recommend

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// SchemaVersion is bumped on breaking changes to Recommendation.
const SchemaVersion = "1"

// Label values for saving numbers.
const (
	LabelEstimate = "estimate"
	LabelMeasured = "measured"
)

// Replay statuses.
const (
	ReplayPass          = "pass"
	ReplayFail          = "fail"
	ReplayNotApplicable = "not_applicable"
	ReplayInsufficient  = "insufficient_data"
)

// Sizes are rough change sizes.
const (
	SizeS = "S"
	SizeM = "M"
	SizeL = "L"
)

// Rules are the stable rule identifiers.
const (
	RuleDocsOnlySkip     = "docs-only-skip"
	RuleDuplicateLanes   = "duplicate-lanes"
	RuleShardImbalance   = "shard-imbalance"
	RuleCancelledWaste   = "cancelled-waste"
	RuleHighRerunRate    = "high-rerun-rate"
	RuleRetryInflatedHds = "retry-inflated-heads"
)

// Waste class rules, one per class of the waste table that is not already
// covered by RuleCancelledWaste.
const (
	RuleUnchangedSched = "unchanged-schedule-waste"
	RuleDuplicateEvent = "duplicate-event-waste"
	RuleRedRerun       = "red-rerun-waste"
	RuleTimedOut       = "timed-out-waste"
	RuleWaitPolling    = "wait-polling-waste"
)

// BaseLabel marks every issue Buzzsaw renders.
const BaseLabel = "buzzsaw"

const idLen = 12

// Metric is one measured number cited as evidence.
type Metric struct {
	Name  string  `json:"name"`
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

// Evidence is why the rule fired.
type Evidence struct {
	Summary string   `json:"summary"`
	Metrics []Metric `json:"metrics"`
}

// Target names what a change applies to.
type Target struct {
	Workflow string `json:"workflow,omitempty"`
	Job      string `json:"job,omitempty"`
}

// ProposedChange describes the change without applying it.
type ProposedChange struct {
	Kind        string `json:"kind"`
	Description string `json:"description"`
	Target      Target `json:"target"`
}

// Saving is minutes saved per head with an honesty label.
type Saving struct {
	Value float64 `json:"value"`
	Label string  `json:"label"` // estimate | measured
	Basis string  `json:"basis"`
}

// Replay is the deterministic safety result over recent merged PRs.
type Replay struct {
	Status      string   `json:"status"` // pass | fail | not_applicable | insufficient_data
	PRsChecked  int      `json:"prs_checked"`
	PRsAffected int      `json:"prs_affected"`
	Violations  []string `json:"violations"`
	Detail      string   `json:"detail"`
}

// SafetyCheck pairs the check description with its replay result. Safety is
// decided by this code, never by an agent.
type SafetyCheck struct {
	Description string `json:"description"`
	Replay      Replay `json:"replay"`
}

// Recommendation is the contract. Field names are the JSON schema.
type Recommendation struct {
	ID                 string         `json:"id"`
	Rule               string         `json:"rule"`
	Title              string         `json:"title"`
	Evidence           Evidence       `json:"evidence"`
	ProposedChange     ProposedChange `json:"proposed_change"`
	Outcome            string         `json:"outcome"`
	AcceptanceCriteria []string       `json:"acceptance_criteria"`
	EstMinutesSaved    Saving         `json:"est_minutes_saved_per_head"`
	EstWallSaved       *Saving        `json:"est_wall_minutes_saved_per_head,omitempty"`
	SafetyCheck        SafetyCheck    `json:"safety_check"`
	Rollback           string         `json:"rollback"`
	Size               string         `json:"size"`
	Labels             []string       `json:"labels"`
}

// ID is the stable identifier: a hash of repo, rule and target, so reruns of
// diagnose produce the same ID for the same finding.
func ID(repo, rule string, t Target) string {
	h := sha256.Sum256([]byte(strings.Join([]string{repo, rule, t.Workflow, t.Job}, "\x00")))
	return "bz-" + hex.EncodeToString(h[:])[:idLen]
}
