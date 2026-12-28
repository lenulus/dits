package domain

import (
	"encoding/json"
	"time"
)

// EmittedBy identifies who/what created and emitted the event.
// This is event-level provenance — the orchestration layer.
type EmittedBy struct {
	ActorID ActorID `json:"actor_id"`
	AgentID string  `json:"agent_id,omitempty"`
	Version string  `json:"version,omitempty"`
}

// ProducedBy identifies who/what produced the referenced content.
// This is content-level provenance — the subject layer.
type ProducedBy struct {
	ActorID            ActorID  `json:"actor_id"`
	AgentID            string   `json:"agent_id,omitempty"`
	Model              string   `json:"model,omitempty"`
	Tool               string   `json:"tool,omitempty"`
	Version            string   `json:"version,omitempty"`
	PromptRef          string   `json:"prompt_ref,omitempty"`
	SourceArtifactRefs []string `json:"source_artifact_refs,omitempty"`
}

// WorkItem is the primary coordination object. Materialized from events.
// Generalizes Issue from v1. An "issue" is a work item with kind=issue.
type WorkItem struct {
	ID       WorkItemID
	SharedID SharedID
	Kind     string // task, issue, investigation, plan, decision, execution, handoff, eval
	Title    string
	Body     string
	Status   string
	Priority string
	Labels   []string
	Assignees []ActorID

	// Coordination state
	LeaseHolder        *ActorID
	LeaseExpiresAt     *time.Time
	LeaseID            *LeaseID  // current active lease identity
	LeaseGeneration    uint64    // monotonically increasing per work item
	CurrentAttempt     *AttemptID
	Blocked            bool
	BlockedReason      string
	FailedAttempt      *AttemptID // latest attempt to finish, if it failed and must not be retried until reopened
	CompletedAttempt   *AttemptID // completed attempt whose result stands; nil if none or sent back for rework
	RetainedOutcomeRef *string // subject ref of the currently retained output

	// Timestamps
	CreatedBy ActorID
	CreatedAt time.Time
	UpdatedAt time.Time
	ClosedAt  *time.Time

	// Collections
	Comments     []Comment
	Artifacts    []Artifact
	Relations    []Relation
	Checkpoints  []Checkpoint
	Observations []Observation
	Findings     []Finding
	Attempts     []ExecutionAttempt
	Evals        []Eval
	Outcomes     []Outcome
	Plans        []Plan
	Handoffs     []Handoff
	Reviews      []Review

	EventCount int
	HeadEvents []EventID

	// retainedSinceCompletion is reducer scratch state: an outcome was retained
	// after the latest completion. See rejectCompletion.
	retainedSinceCompletion bool
}

// Comment on a work item.
type Comment struct {
	EventID    EventID
	ActorID    ActorID
	Body       string
	ProducedBy *ProducedBy
	Timestamp  time.Time
}

// Artifact is a content-addressed file with type, semantic role, and provenance.
// Generalizes Attachment from v1.
type Artifact struct {
	ID           ArtifactID
	ContentHash  string // sha256:<hex>
	Filename     string
	MimeType     string
	SizeBytes    int64
	ArtifactType string // log, patch, screenshot, report, json_output, trace, plan, model_response
	SemanticRole string // evidence, proposal, intermediate_output, final_output, review_input, debug_trace
	ProducedBy   *ProducedBy
	AddedBy      ActorID
	AddedAt      time.Time
}

// SemanticRoles are what an artifact can be for.
var SemanticRoles = []string{"evidence", "proposal", "intermediate_output", "final_output", "review_input", "debug_trace"}

// Relation links two work items.
type Relation struct {
	Type           string
	TargetWorkItem WorkItemID
}

// ExecutionAttempt tracks a single attempt to execute a work item.
type ExecutionAttempt struct {
	AttemptID      AttemptID
	Number         uint32 // derived from authoritative ordering during materialization
	ActorID        ActorID
	StartedAt      time.Time
	CompletedAt    *time.Time
	Status         string // running, completed, failed, abandoned
	Summary        string // what a completed attempt did, or why it failed
	LastCheckpoint *EventID
	Authoritative  bool // false if a concurrent lease beat the one it was started under
}

// Checkpoint records progress within an execution attempt.
type Checkpoint struct {
	EventID   EventID
	AttemptID AttemptID
	Summary   string
	Progress  float64         // 0.0 - 1.0
	NextStep  string
	Data      json.RawMessage // arbitrary structured state
	Timestamp time.Time
}

// Observation is an unstructured record of something noticed.
type Observation struct {
	EventID    EventID
	Summary    string
	Data       json.RawMessage
	ProducedBy *ProducedBy
	Timestamp  time.Time
}

// Finding is a structured epistemic assertion — what was observed, concluded, or hypothesized.
type Finding struct {
	EventID      EventID
	Statement    string
	Confidence   float64 // 0.0 - 1.0
	Source       string
	EvidenceRefs []string // artifact content hashes
	ProducedBy   *ProducedBy
	Retracted    bool
	Timestamp    time.Time
}

// Eval is a structured, repeatable machine-performed assessment, or a request
// for one. Eval = machine judgment. Review = human judgment.
type Eval struct {
	EvalID      EvalID
	EventID     EventID // of the verdict; while pending, of the request
	Scope       string  // what to judge
	RequestedBy ActorID
	RequestedAt *time.Time
	SubjectKind string // work_item, artifact, attempt, finding, plan
	SubjectRef  string // ID or content hash of the subject being evaluated
	RubricRef   string // optional reference to the rubric/policy used
	Summary     string // human-readable summary of the eval result
	Metrics     json.RawMessage
	Verdict     string // empty while pending; pass, fail, partial, etc.
	ProducedBy  *ProducedBy
	Timestamp   time.Time
}

// Outcome records a selection decision — which output was retained or discarded.
type Outcome struct {
	EventID     EventID
	SubjectKind string // attempt, artifact
	SubjectRef  string // attempt ID, artifact ID, or content hash
	Decision    string // "retained" or "discarded"
	Reason      string
	EvalRef     string // optional — eval that informed this decision
	ActorID     ActorID
	Timestamp   time.Time
}

// Decision states shared by plans, handoffs and reviews.
const (
	DecisionPending  = "pending"
	DecisionAccepted = "accepted"
	DecisionRejected = "rejected"
)

// Review verdicts.
const (
	VerdictApprove        = "approve"
	VerdictRequestChanges = "request_changes"
	VerdictReject         = "reject"
)

// Plan is a proposed plan and the decision on it. It is identified by the
// event that proposed it.
type Plan struct {
	EventID    EventID
	Summary    string
	Plan       string
	ProposedBy ActorID
	ProposedAt time.Time
	Status     string // pending, accepted, rejected
	DecidedBy  ActorID
	Comment    string // acceptance comment or rejection reason
}

// Handoff is an offer of the work item to another actor and their answer.
type Handoff struct {
	ID       HandoffID
	From     ActorID
	To       ActorID
	Context  string
	OfferedAt time.Time
	Status   string // pending, accepted, rejected
	Comment  string // acceptance comment or rejection reason
}

// Review is a request for human judgment and the verdict given.
type Review struct {
	ID          ReviewID
	Scope       string
	RequestedBy ActorID
	RequestedAt time.Time
	Verdict     string // empty while pending; approve, request_changes, reject
	ReviewedBy  ActorID
	ReviewedAt  *time.Time
	Comment     string
	Stale       bool // the work was redone or reopened after this verdict
}

// Approvals counts the reviewers whose latest verdict approves the current
// version of the work. Actors who worked on the item can't approve it.
func (wi *WorkItem) Approvals() int {
	latest := map[ActorID]Review{}
	for _, r := range wi.Reviews {
		if r.ReviewedAt == nil {
			continue
		}
		if prev, ok := latest[r.ReviewedBy]; !ok || !r.ReviewedAt.Before(*prev.ReviewedAt) {
			latest[r.ReviewedBy] = r
		}
	}
	for _, a := range wi.Attempts {
		delete(latest, a.ActorID)
	}
	n := 0
	for _, r := range latest {
		if r.Verdict == VerdictApprove && !r.Stale {
			n++
		}
	}
	return n
}
