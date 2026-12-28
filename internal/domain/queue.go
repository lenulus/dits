package domain

import (
	"cmp"
	"slices"
	"strings"
)

// Queue decides which of a project's items can be picked up. Unlike IsReady,
// which looks at one item alone, it knows what each item is waiting for.
type Queue struct {
	meta    *MetaConfig
	byID    map[WorkItemID]*WorkItem
	waiting map[WorkItemID][]WorkItemID
	holdsUp map[WorkItemID][]WorkItemID // the reverse, without parents
	items   []WorkItem
}

// NewQueue takes all of a project's items, closed ones included.
//
// An item waits for the items it depends on or is blocked by, and a parent
// waits for its children, until they are done. An item that is not known here
// is not waited for.
func NewQueue(items []WorkItem, meta *MetaConfig) *Queue {
	q := &Queue{
		meta: meta, items: items,
		byID:    make(map[WorkItemID]*WorkItem, len(items)),
		waiting: make(map[WorkItemID][]WorkItemID),
		holdsUp: make(map[WorkItemID][]WorkItemID),
	}
	for i := range items {
		q.byID[items[i].ID] = &items[i]
	}
	// A parent waits for its children, but does not pass its priority on to them.
	wait := func(id, on WorkItemID, urges bool) {
		other := q.byID[on]
		if id == on || other == nil || meta.IsDone(other) || slices.Contains(q.waiting[id], on) {
			return
		}
		q.waiting[id] = append(q.waiting[id], on)
		if urges {
			q.holdsUp[on] = append(q.holdsUp[on], id)
		}
	}
	for i := range items {
		wi := &items[i]
		for _, r := range wi.Relations {
			switch r.Type {
			case "depends_on", "blocked_by":
				wait(wi.ID, r.TargetWorkItem, true)
			case "blocks", "depended_on_by":
				wait(r.TargetWorkItem, wi.ID, true)
			case "parent_of":
				wait(wi.ID, r.TargetWorkItem, false)
			case "child_of":
				wait(r.TargetWorkItem, wi.ID, false)
			}
		}
	}
	return q
}

// Items returns every item, in the order given to NewQueue.
func (q *Queue) Items() []WorkItem { return q.items }

// IsDone reports whether an item's status ends its workflow.
func (q *Queue) IsDone(wi *WorkItem) bool { return q.meta.IsDone(wi) }

// Relations returns an item's relations, those recorded on the other item
// included, each once.
func (q *Queue) Relations(id WorkItemID) []Relation {
	var out []Relation
	if wi := q.byID[id]; wi != nil {
		out = slices.Clone(wi.Relations)
	}
	for i := range q.items {
		for _, r := range q.items[i].Relations {
			if r.TargetWorkItem != id || q.items[i].ID == id {
				continue
			}
			back := Relation{Type: "is target of " + r.Type + " from", TargetWorkItem: q.items[i].ID}
			for _, t := range q.meta.RelationTypes {
				if t.Slug == r.Type && t.Inverse != "" {
					back.Type = t.Inverse
				}
			}
			if !slices.Contains(out, back) {
				out = append(out, back)
			}
		}
	}
	return out
}

// ApprovalsNeeded returns how many more approvals an item needs to be closed.
func (q *Queue) ApprovalsNeeded(wi *WorkItem) int {
	return max(0, q.meta.RequiredReviews(wi.Kind)-wi.Approvals())
}

// Item returns an item by ID, or nil if it is not known.
func (q *Queue) Item(id WorkItemID) *WorkItem { return q.byID[id] }

// WaitingFor returns the unfinished items that id waits for.
func (q *Queue) WaitingFor(id WorkItemID) []*WorkItem {
	var out []*WorkItem
	for _, on := range q.waiting[id] {
		out = append(out, q.byID[on])
	}
	return out
}

// IsReady reports whether an item can be picked up now.
func (q *Queue) IsReady(wi *WorkItem) bool {
	return IsReady(wi, nil) && q.meta.IsOpen(wi) && len(q.waiting[wi.ID]) == 0
}

// HoldsUp returns the unfinished items that cannot start before id is done,
// directly or through others.
func (q *Queue) HoldsUp(id WorkItemID) []*WorkItem {
	seen := map[WorkItemID]bool{id: true}
	var out []*WorkItem
	for next := []WorkItemID{id}; len(next) > 0; next = next[1:] {
		for _, other := range q.holdsUp[next[0]] {
			if wi := q.byID[other]; !seen[other] && !q.IsDone(wi) {
				seen[other] = true
				out = append(out, wi)
				next = append(next, other)
			}
		}
	}
	return out
}

// Ready returns the given items that can be picked up now, in the order to do
// them. An item is as urgent as the most urgent item it holds up; then come
// those with the higher priority of their own, those that hold up more, and
// the older ones.
func (q *Queue) Ready(items []WorkItem) []WorkItem {
	type entry struct {
		wi                   WorkItem
		urgency, own, others int
	}
	rank := func(wi *WorkItem) int { return slices.Index(q.meta.Priorities, wi.Priority) }
	var ready []entry
	for i := range items {
		if !q.IsReady(&items[i]) {
			continue
		}
		e := entry{wi: items[i], own: rank(&items[i])}
		e.urgency = e.own
		for _, other := range q.HoldsUp(items[i].ID) {
			e.urgency = max(e.urgency, rank(other))
			e.others++
		}
		ready = append(ready, e)
	}
	slices.SortStableFunc(ready, func(a, b entry) int {
		return cmp.Or(b.urgency-a.urgency, b.own-a.own, b.others-a.others, a.wi.CreatedAt.Compare(b.wi.CreatedAt))
	})
	out := make([]WorkItem, len(ready))
	for i, e := range ready {
		out[i] = e.wi
	}
	return out
}

// IsDone reports whether an item's status ends its workflow.
func (m *MetaConfig) IsDone(wi *WorkItem) bool {
	if wi.Status == "closed" {
		return true
	}
	slug := ""
	for _, k := range m.WorkKinds {
		if k.Slug == wi.Kind {
			slug = k.WorkflowSlug
		}
	}
	for _, w := range m.Workflows {
		if slug != "" && w.Slug != slug {
			continue
		}
		for _, s := range w.Statuses {
			if s.Slug == wi.Status && s.Category == "done" {
				return true
			}
		}
	}
	return false
}

// Ask is something an item is waiting for a particular actor to do.
type Ask struct {
	Item *WorkItem
	Kind string // handoff, plan, review, eval, result, lease, interrupted or assignment
	ID   string // of the handoff, plan, review or eval
	From ActorID
	Text string
	Body string
}

// Asks lists what is waiting on an actor: handoffs to them, plans, reviews and
// evals that others want answered, results of items they created or completed, their
// interrupted attempts, and unfinished items they hold or are assigned.
func (q *Queue) Asks(me ActorID) []Ask {
	var out []Ask
	for i := range q.items {
		wi := &q.items[i]
		if q.IsDone(wi) {
			continue
		}
		for _, h := range wi.Handoffs {
			if h.Status == DecisionPending && h.To == me {
				out = append(out, Ask{wi, "handoff", string(h.ID), h.From, h.Context, ""})
			}
		}
		for _, p := range wi.Plans {
			if p.Status == DecisionPending && p.ProposedBy != me {
				out = append(out, Ask{wi, "plan", string(p.EventID), p.ProposedBy, p.Summary, p.Plan})
			}
		}
		for _, r := range wi.Reviews {
			if r.Verdict == "" && r.RequestedBy != me {
				out = append(out, Ask{wi, "review", string(r.ID), r.RequestedBy, r.Scope, ""})
			}
		}
		for _, e := range wi.Evals {
			if e.Verdict == "" && e.RequestedBy != me {
				out = append(out, Ask{wi, "eval", string(e.EvalID), e.RequestedBy, e.Scope, e.Instructions()})
			}
		}
		switch {
		case wi.CompletedAttempt != nil:
			for _, a := range wi.Attempts {
				if a.AttemptID == *wi.CompletedAttempt && (a.ActorID == me || wi.CreatedBy == me) {
					out = append(out, Ask{wi, "result", string(a.AttemptID), a.ActorID, a.Summary, ""})
				}
			}
		case wi.LeaseHolder != nil && *wi.LeaseHolder == me:
			out = append(out, Ask{Item: wi, Kind: "lease"})
		case wi.Interrupted() != nil && wi.Interrupted().ActorID == me:
			out = append(out, Ask{Item: wi, Kind: "interrupted", ID: string(wi.Interrupted().AttemptID), Text: wi.LastCheckpoint()})
		case slices.Contains(wi.Assignees, me):
			out = append(out, Ask{Item: wi, Kind: "assignment"})
		}
	}
	return out
}

// Instructions says what a requested eval is about and by which rubric to judge.
func (e *Eval) Instructions() string {
	var lines []string
	if e.SubjectKind != "" || e.SubjectRef != "" {
		lines = append(lines, strings.TrimSpace("Subject: "+e.SubjectKind+" "+e.SubjectRef))
	}
	if e.RubricRef != "" {
		lines = append(lines, "Rubric: "+e.RubricRef)
	}
	return strings.Join(lines, "\n")
}

// Interrupted returns an attempt left running after its lease ended, or nil.
func (wi *WorkItem) Interrupted() *ExecutionAttempt {
	if wi.LeaseHolder != nil {
		return nil
	}
	return wi.Running()
}

// Running returns the attempt that has not ended, or nil.
func (wi *WorkItem) Running() *ExecutionAttempt {
	if wi.CurrentAttempt == nil {
		return nil
	}
	return findAttemptInSlice(wi.Attempts, *wi.CurrentAttempt)
}

// LastCheckpoint returns the text of the latest checkpoint, or "".
func (wi *WorkItem) LastCheckpoint() string {
	if n := len(wi.Checkpoints); n > 0 {
		return wi.Checkpoints[n-1].Summary
	}
	return ""
}

// ReadyFor returns what an actor should pick up, the first item first: their own
// interrupted work, then what is assigned to them, then the rest as Ready has
// it. Items meant for others, by assignment or a pending handoff, are left out.
func (q *Queue) ReadyFor(me ActorID, items []WorkItem) []WorkItem {
	rank := func(wi *WorkItem) int {
		if a := wi.Interrupted(); a != nil && a.ActorID == me {
			return 0
		}
		if slices.Contains(wi.Assignees, me) {
			return 1
		}
		return 2
	}
	out := slices.DeleteFunc(q.Ready(items), func(wi WorkItem) bool {
		if rank(&wi) < 2 {
			return false
		}
		toOther := slices.ContainsFunc(wi.Handoffs, func(h Handoff) bool { return h.Status == DecisionPending && h.To != me })
		return len(wi.Assignees) > 0 || toOther
	})
	slices.SortStableFunc(out, func(a, b WorkItem) int { return rank(&a) - rank(&b) })
	return out
}
