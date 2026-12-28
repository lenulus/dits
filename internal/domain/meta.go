package domain

import (
	"fmt"
	"strings"
)

// MetaConfig defines the project's structured vocabulary and coordination policies.
type MetaConfig struct {
	Version    MetaVersion `json:"version"`
	ProjectKey string      `json:"project_key"`

	// Work structure
	WorkKinds  []WorkKind `json:"work_kinds"`
	Workflows  []Workflow `json:"workflows"`
	Priorities []string   `json:"priorities"`
	Labels     []Label    `json:"labels"`

	// Artifact & evidence
	ArtifactTypes []ArtifactType `json:"artifact_types"`
	EvidenceTypes []EvidenceType `json:"evidence_types"`

	// Relations
	RelationTypes []RelationType `json:"relation_types"`

	// Policies
	LeasePolicies  []LeasePolicy  `json:"lease_policies"`
	ReviewPolicies []ReviewPolicy `json:"review_policies"`
}

type Label struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Color       string `json:"color,omitempty"`
	Description string `json:"description,omitempty"`
}

type Workflow struct {
	Slug        string           `json:"slug"`
	Name        string           `json:"name"`
	Statuses    []WorkflowStatus `json:"statuses"`
	Transitions []Transition     `json:"transitions"`
}

type WorkflowStatus struct {
	Slug     string `json:"slug"`
	Name     string `json:"name"`
	Category string `json:"category"` // "open", "in_progress", "done"
}

type Transition struct {
	From string `json:"from"` // "*" means any
	To   string `json:"to"`
}

type WorkKind struct {
	Slug         string `json:"slug"`
	Name         string `json:"name"`
	WorkflowSlug string `json:"workflow_slug"`
	Description  string `json:"description,omitempty"`
}

type ArtifactType struct {
	Slug      string   `json:"slug"`
	Name      string   `json:"name"`
	MimeTypes []string `json:"mime_types,omitempty"`
}

type EvidenceType struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

type RelationType struct {
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Inverse string `json:"inverse,omitempty"`
}

// DefaultLeaseSec is how long a lease lasts unless a policy says otherwise.
// Agents often work longer than a few minutes between checkpoints, and once a
// lease ends someone else can take over the work.
const DefaultLeaseSec = 30 * 60

type LeasePolicy struct {
	WorkKindSlug       string `json:"work_kind_slug"`
	DefaultDurationSec int    `json:"default_duration_sec"`
	MaxDurationSec     int    `json:"max_duration_sec"`
	// MaxRenewals is 0 if there is no limit. It is left out then, as agents read
	// "max_renewals": 0 as a ban.
	MaxRenewals int `json:"max_renewals,omitempty"`
}

type ReviewPolicy struct {
	WorkKindSlug    string `json:"work_kind_slug"`
	RequiredReviews int    `json:"required_reviews"`
}

// --- Validation ---

func (m *MetaConfig) HasLabel(slug string) bool {
	for _, l := range m.Labels {
		if l.Slug == slug {
			return true
		}
	}
	return false
}

func (m *MetaConfig) HasStatus(status string) bool {
	for _, w := range m.Workflows {
		for _, s := range w.Statuses {
			if s.Slug == status {
				return true
			}
		}
	}
	return false
}

// IsOpen reports whether an item's status means that work can start. What a
// status means depends on the workflow of the item's kind. One which that
// workflow does not have, from before a change to it, counts as open if any
// workflow has it as open. Without any open status, everything is open.
func (m *MetaConfig) IsOpen(wi *WorkItem) bool {
	if m == nil {
		return true
	}
	own := ""
	for _, k := range m.WorkKinds {
		if k.Slug == wi.Kind {
			own = k.WorkflowSlug
		}
	}
	anyOpen, elsewhere := false, false
	for _, w := range m.Workflows {
		for _, s := range w.Statuses {
			open := s.Category == "open"
			anyOpen = anyOpen || open
			if s.Slug != wi.Status {
				continue
			}
			if own != "" && w.Slug == own {
				return open
			}
			elsewhere = elsewhere || open
		}
	}
	return elsewhere || !anyOpen
}

func (m *MetaConfig) HasWorkKind(slug string) bool {
	for _, k := range m.WorkKinds {
		if k.Slug == slug {
			return true
		}
	}
	return false
}

func (m *MetaConfig) HasPriority(priority string) bool {
	for _, p := range m.Priorities {
		if p == priority {
			return true
		}
	}
	return false
}

func (m *MetaConfig) HasArtifactType(slug string) bool {
	for _, t := range m.ArtifactTypes {
		if t.Slug == slug {
			return true
		}
	}
	return false
}

func (m *MetaConfig) HasEvidenceType(slug string) bool {
	for _, t := range m.EvidenceTypes {
		if t.Slug == slug {
			return true
		}
	}
	return false
}

func (m *MetaConfig) HasRelationType(slug string) bool {
	for _, t := range m.RelationTypes {
		if t.Slug == slug {
			return true
		}
	}
	return false
}

func (m *MetaConfig) GetWorkflowForKind(kindSlug string) *Workflow {
	wfSlug := ""
	for _, k := range m.WorkKinds {
		if k.Slug == kindSlug {
			wfSlug = k.WorkflowSlug
			break
		}
	}
	if wfSlug == "" {
		return nil
	}
	for i := range m.Workflows {
		if m.Workflows[i].Slug == wfSlug {
			return &m.Workflows[i]
		}
	}
	return nil
}

// ClosedStatus is set by work.closed for every kind, whether or not the kind's
// workflow lists it.
const ClosedStatus = "closed"

// InitialStatus returns the status new and reopened items of a kind start in:
// the first open-category status of its workflow.
func (m *MetaConfig) InitialStatus(kindSlug string) string {
	if w := m.GetWorkflowForKind(kindSlug); w != nil {
		for _, s := range w.Statuses {
			if s.Category == "open" {
				return s.Slug
			}
		}
	}
	return "open"
}

// HasStatus reports whether the workflow lists a status.
func (w *Workflow) HasStatus(slug string) bool {
	for _, s := range w.Statuses {
		if s.Slug == slug {
			return true
		}
	}
	return false
}

// ValidateStatusChange checks that a kind's workflow has the target status and
// allows moving to it. A workflow without transitions allows any move. So does
// an item whose current status is not in its workflow (created before the rules
// were enforced, or since removed), or it could never move again.
func (m *MetaConfig) ValidateStatusChange(kindSlug, from, to string) error {
	w := m.GetWorkflowForKind(kindSlug)
	if w == nil {
		if !m.HasStatus(to) {
			return fmt.Errorf("unknown status %q", to)
		}
		return nil
	}
	if !w.HasStatus(to) {
		valid := make([]string, len(w.Statuses))
		for i, s := range w.Statuses {
			valid[i] = s.Slug
		}
		return fmt.Errorf("status %q is not valid for kind %q; use one of: %s", to, kindSlug, strings.Join(valid, ", "))
	}
	if from == to || len(w.Transitions) == 0 || !w.HasStatus(from) {
		return nil
	}
	for _, t := range w.Transitions {
		if (t.From == "*" || t.From == from) && (t.To == "*" || t.To == to) {
			return nil
		}
	}
	return fmt.Errorf("workflow %q does not allow %s -> %s", w.Slug, from, to)
}

// RequiredReviews returns how many approvals items of a kind need before they
// can be closed. Kinds without a policy need none.
func (m *MetaConfig) RequiredReviews(kindSlug string) int {
	for _, p := range m.ReviewPolicies {
		if p.WorkKindSlug == kindSlug {
			return p.RequiredReviews
		}
	}
	return 0
}

// SetRequiredReviews sets how many approvals a kind needs. Zero removes its
// policy.
func (m *MetaConfig) SetRequiredReviews(kindSlug string, n int) error {
	if !m.HasWorkKind(kindSlug) {
		return fmt.Errorf("unknown work kind %q", kindSlug)
	}
	if n < 0 {
		return fmt.Errorf("required reviews can't be negative")
	}
	policies := []ReviewPolicy{}
	for _, p := range m.ReviewPolicies {
		if p.WorkKindSlug != kindSlug {
			policies = append(policies, p)
		}
	}
	if n > 0 {
		policies = append(policies, ReviewPolicy{WorkKindSlug: kindSlug, RequiredReviews: n})
	}
	m.ReviewPolicies = policies
	m.Version++
	return nil
}

func (m *MetaConfig) GetLeasePolicy(kindSlug string) *LeasePolicy {
	for i := range m.LeasePolicies {
		if m.LeasePolicies[i].WorkKindSlug == kindSlug {
			return &m.LeasePolicies[i]
		}
	}
	return nil
}

// --- Mutation ---

func (m *MetaConfig) AddLabel(label Label) error {
	if m.HasLabel(label.Slug) {
		return fmt.Errorf("label %q already exists", label.Slug)
	}
	m.Labels = append(m.Labels, label)
	m.Version++
	return nil
}

func (m *MetaConfig) RemoveLabel(slug string) error {
	found := false
	result := make([]Label, 0, len(m.Labels))
	for _, l := range m.Labels {
		if l.Slug == slug {
			found = true
			continue
		}
		result = append(result, l)
	}
	if !found {
		return fmt.Errorf("label %q not found", slug)
	}
	m.Labels = result
	m.Version++
	return nil
}

func (m *MetaConfig) AddWorkKind(wk WorkKind) error {
	if m.HasWorkKind(wk.Slug) {
		return fmt.Errorf("work kind %q already exists", wk.Slug)
	}
	// Verify workflow exists.
	found := false
	for _, w := range m.Workflows {
		if w.Slug == wk.WorkflowSlug {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("workflow %q not found", wk.WorkflowSlug)
	}
	m.WorkKinds = append(m.WorkKinds, wk)
	m.Version++
	return nil
}

func (m *MetaConfig) RemoveWorkKind(slug string) error {
	found := false
	result := make([]WorkKind, 0, len(m.WorkKinds))
	for _, k := range m.WorkKinds {
		if k.Slug == slug {
			found = true
			continue
		}
		result = append(result, k)
	}
	if !found {
		return fmt.Errorf("work kind %q not found", slug)
	}
	m.WorkKinds = result
	m.Version++
	return nil
}

func (m *MetaConfig) AddArtifactType(at ArtifactType) error {
	if m.HasArtifactType(at.Slug) {
		return fmt.Errorf("artifact type %q already exists", at.Slug)
	}
	m.ArtifactTypes = append(m.ArtifactTypes, at)
	m.Version++
	return nil
}

func (m *MetaConfig) AddRelationType(rt RelationType) error {
	if m.HasRelationType(rt.Slug) {
		return fmt.Errorf("relation type %q already exists", rt.Slug)
	}
	m.RelationTypes = append(m.RelationTypes, rt)
	m.Version++
	return nil
}

func DefaultMetaConfig(projectKey string) MetaConfig {
	return MetaConfig{
		Version:    1,
		ProjectKey: projectKey,
		WorkKinds: []WorkKind{
			{Slug: "task", Name: "Task", WorkflowSlug: "default"},
			{Slug: "issue", Name: "Issue", WorkflowSlug: "default"},
			{Slug: "investigation", Name: "Investigation", WorkflowSlug: "default"},
			{Slug: "plan", Name: "Plan", WorkflowSlug: "default"},
			{Slug: "decision", Name: "Decision", WorkflowSlug: "default"},
			{Slug: "execution", Name: "Execution", WorkflowSlug: "execution"},
			{Slug: "handoff", Name: "Handoff", WorkflowSlug: "default"},
			{Slug: "eval", Name: "Eval", WorkflowSlug: "default"},
		},
		Workflows: []Workflow{
			{
				Slug: "default",
				Name: "Default",
				Statuses: []WorkflowStatus{
					{Slug: "open", Name: "Open", Category: "open"},
					{Slug: "in_progress", Name: "In Progress", Category: "in_progress"},
					{Slug: "closed", Name: "Closed", Category: "done"},
				},
				Transitions: []Transition{
					{From: "*", To: "open"},
					{From: "*", To: "in_progress"},
					{From: "*", To: "closed"},
				},
			},
			{
				Slug: "execution",
				Name: "Execution",
				Statuses: []WorkflowStatus{
					{Slug: "pending", Name: "Pending", Category: "open"},
					{Slug: "active", Name: "Active", Category: "in_progress"},
					{Slug: "completed", Name: "Completed", Category: "done"},
					{Slug: "failed", Name: "Failed", Category: "done"},
				},
				Transitions: []Transition{
					{From: "*", To: "pending"},
					{From: "*", To: "active"},
					{From: "*", To: "completed"},
					{From: "*", To: "failed"},
				},
			},
			{
				Slug: "review",
				Name: "Review",
				Statuses: []WorkflowStatus{
					{Slug: "pending_review", Name: "Pending Review", Category: "open"},
					{Slug: "in_review", Name: "In Review", Category: "in_progress"},
					{Slug: "approved", Name: "Approved", Category: "done"},
					{Slug: "changes_requested", Name: "Changes Requested", Category: "in_progress"},
					{Slug: "rejected", Name: "Rejected", Category: "done"},
				},
				Transitions: []Transition{
					{From: "*", To: "pending_review"},
					{From: "*", To: "in_review"},
					{From: "*", To: "approved"},
					{From: "*", To: "changes_requested"},
					{From: "*", To: "rejected"},
				},
			},
		},
		Priorities: []string{"low", "medium", "high", "critical"},
		Labels:     []Label{},
		ArtifactTypes: []ArtifactType{
			{Slug: "log", Name: "Log"},
			{Slug: "patch", Name: "Patch"},
			{Slug: "screenshot", Name: "Screenshot"},
			{Slug: "report", Name: "Report"},
			{Slug: "json_output", Name: "JSON Output"},
			{Slug: "trace", Name: "Trace"},
			{Slug: "plan", Name: "Plan"},
			{Slug: "model_response", Name: "Model Response"},
		},
		EvidenceTypes: []EvidenceType{
			{Slug: "observation", Name: "Observation"},
			{Slug: "measurement", Name: "Measurement"},
			{Slug: "test_result", Name: "Test Result"},
			{Slug: "log_analysis", Name: "Log Analysis"},
		},
		RelationTypes: []RelationType{
			{Slug: "blocks", Name: "Blocks", Inverse: "blocked_by"},
			{Slug: "blocked_by", Name: "Blocked by", Inverse: "blocks"},
			{Slug: "depends_on", Name: "Depends on", Inverse: "depended_on_by"},
			{Slug: "parent_of", Name: "Parent of", Inverse: "child_of"},
			{Slug: "child_of", Name: "Child of", Inverse: "parent_of"},
			{Slug: "relates_to", Name: "Relates to", Inverse: "relates_to"},
			{Slug: "duplicates", Name: "Duplicates", Inverse: "duplicated_by"},
			{Slug: "derived_from", Name: "Derived from", Inverse: "derived_into"},
			{Slug: "supersedes", Name: "Supersedes", Inverse: "superseded_by"},
		},
		LeasePolicies: []LeasePolicy{
			{WorkKindSlug: "execution", DefaultDurationSec: DefaultLeaseSec, MaxDurationSec: 3600, MaxRenewals: 10},
		},
		ReviewPolicies: []ReviewPolicy{},
	}
}
