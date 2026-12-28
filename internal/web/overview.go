package web

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/store"
)

// How many items a list on the overview shows. The rest are a click away.
const shown = 12

// need is something that a person has to look at.
type need struct {
	ref
	What string // what kind of thing it is
	Who  string // who asks, or who it is about
	When time.Time
	Text string
	Do   []string // the commands that settle it, one way or the other
}

// task is an item that someone is working on.
type task struct {
	ref
	Who      string
	Since    time.Time
	Heard    time.Time // when they last recorded progress; zero if never
	Quiet    bool      // most of the lease has gone by since
	Until    time.Time
	Last     string // checkpoint
	Progress int    // percent; 0 if not told
}

// row is an item in a plain list.
type row struct {
	ref
	Kind, Priority string
	State          state
	When           time.Time
	By, Text       string
}

type overviewData struct {
	Needs                 []need
	Working               []task
	Next, Waiting, Done   []row
	MoreNext, MoreWaiting int
	MoreDone              int
	Changed               time.Time
	Any                   bool
}

// The counts are of all, not only of those shown.
func (d overviewData) NextCount() int    { return len(d.Next) + d.MoreNext }
func (d overviewData) WaitingCount() int { return len(d.Waiting) + d.MoreWaiting }
func (d overviewData) DoneCount() int    { return len(d.Done) + d.MoreDone }

func (p *Pages) overview(w http.ResponseWriter, r *http.Request) {
	pr, err := p.load(r.Context())
	if err != nil {
		p.fail(w, r, err)
		return
	}
	d := overviewData{Needs: pr.needs(), Working: pr.working(), Any: len(pr.q.Items()) > 0}
	all := pr.q.Items()
	for _, wi := range pr.q.Ready(all) {
		d.Next = append(d.Next, pr.row(&wi))
	}
	for i := range all {
		wi := &all[i]
		if wi.UpdatedAt.After(d.Changed) {
			d.Changed = wi.UpdatedAt
		}
		switch {
		case pr.q.IsDone(wi):
			d.Done = append(d.Done, pr.row(wi))
		case wi.LeaseHolder == nil && !wi.Blocked && wi.CompletedAttempt == nil && wi.FailedAttempt == nil && len(pr.q.WaitingFor(wi.ID)) > 0:
			d.Waiting = append(d.Waiting, pr.row(wi))
		}
	}
	slices.SortStableFunc(d.Done, func(a, b row) int { return b.When.Compare(a.When) })
	d.Next, d.MoreNext = first(d.Next)
	d.Waiting, d.MoreWaiting = first(d.Waiting)
	d.Done, d.MoreDone = first(d.Done)
	p.render(w, r, "overview", pr, "Overview", d)
}

func first(rows []row) ([]row, int) {
	n := min(len(rows), shown)
	return rows[:n], len(rows) - n
}

// items lists every item, the latest change first.
func (p *Pages) items(w http.ResponseWriter, r *http.Request) {
	const most = 500
	pr, err := p.load(r.Context())
	if err != nil {
		p.fail(w, r, err)
		return
	}
	query := r.URL.Query().Get("q")
	found := pr.q.Items()
	if query != "" {
		if found, err = p.db.ListWorkItems(r.Context(), store.WorkItemFilter{Query: query}); err != nil {
			p.fail(w, r, err)
			return
		}
	}
	rows := make([]row, len(found))
	for i := range found {
		rows[i] = pr.row(&found[i])
		rows[i].When = found[i].UpdatedAt
	}
	slices.SortStableFunc(rows, func(a, b row) int { return b.When.Compare(a.When) })
	n := min(len(rows), most)
	p.render(w, r, "items", pr, "All items", map[string]any{"Query": query, "Rows": rows[:n], "Found": len(rows), "More": len(rows) - n})
}

func (pr *project) row(wi *domain.WorkItem) row {
	r := row{ref: refTo(wi), Kind: wi.Kind, Priority: wi.Priority, State: pr.state(wi), When: wi.UpdatedAt}
	if wi.ClosedAt != nil {
		r.When = *wi.ClosedAt
	}
	for _, a := range wi.Attempts {
		if a.Status == "completed" {
			r.By, r.Text = pr.name(a.ActorID), a.Summary
		}
	}
	return r
}

// state says how things stand with an item. Tone is ok, busy, stop, wait or
// done; On are the items it waits for.
type state struct {
	Tone, Text string
	On         []ref
}

func (pr *project) state(wi *domain.WorkItem) state {
	waiting := pr.q.WaitingFor(wi.ID)
	switch {
	case pr.q.IsDone(wi):
		return state{Tone: "done", Text: wi.Status}
	case wi.LeaseHolder != nil:
		return state{Tone: "busy", Text: pr.name(*wi.LeaseHolder) + " is on it"}
	case wi.Blocked:
		return state{Tone: "stop", Text: "blocked"}
	case wi.CompletedAttempt != nil:
		return state{Tone: "stop", Text: "completed, not closed"}
	case wi.FailedAttempt != nil:
		return state{Tone: "stop", Text: "failed"}
	case len(waiting) > 0:
		s := state{Tone: "wait", Text: "waits for"}
		for _, on := range waiting {
			s.On = append(s.On, refTo(on))
		}
		return s
	case wi.Interrupted() != nil:
		return state{Tone: "stop", Text: pr.name(wi.Interrupted().ActorID) + " was interrupted"}
	case pr.q.IsReady(wi):
		s := state{Tone: "ok", Text: "ready"}
		switch n := len(pr.q.HoldsUp(wi.ID)); {
		case n == 1:
			s.Text = "ready; holds up 1 other"
		case n > 1:
			s.Text = fmt.Sprintf("ready; holds up %d others", n)
		}
		return s
	}
	return state{Tone: "wait", Text: wi.Status}
}

// heard is when whoever made an attempt last recorded anything about it, and
// what that was.
func heard(wi *domain.WorkItem, a *domain.ExecutionAttempt) (at time.Time, last domain.Checkpoint) {
	at = a.StartedAt
	for _, c := range wi.Checkpoints {
		if c.AttemptID == a.AttemptID && !c.Timestamp.Before(at) {
			at, last = c.Timestamp, c
		}
	}
	return at, last
}

func (pr *project) working() []task {
	var out []task
	items := pr.q.Items()
	for i := range items {
		if wi := &items[i]; !pr.q.IsDone(wi) && wi.LeaseHolder != nil {
			out = append(out, pr.task(wi))
		}
	}
	slices.SortStableFunc(out, func(a, b task) int { return a.Since.Compare(b.Since) })
	return out
}

// task tells of an item that is leased.
func (pr *project) task(wi *domain.WorkItem) task {
	t := task{ref: refTo(wi), Who: pr.name(*wi.LeaseHolder), Since: wi.UpdatedAt}
	if wi.LeaseExpiresAt != nil {
		t.Until = *wi.LeaseExpiresAt
	}
	if a := wi.Running(); a != nil {
		at, last := heard(wi, a)
		t.Since, t.Heard, t.Last, t.Progress = a.StartedAt, last.Timestamp, last.Summary, int(last.Progress*100)
		t.Quiet = pr.now.Sub(at) > 3*t.Until.Sub(pr.now)
	}
	return t
}

// needs lists what waits for a decision or has come to a stop, the longest
// wait first.
func (pr *project) needs() []need {
	var out []need
	items := pr.q.Items()
	for i := range items {
		out = append(out, pr.needsOf(&items[i])...)
	}
	slices.SortStableFunc(out, func(a, b need) int { return a.When.Compare(b.When) })
	return out
}

func (pr *project) needsOf(wi *domain.WorkItem) (out []need) {
	if pr.q.IsDone(wi) {
		return nil
	}
	at := refTo(wi)
	// In what is to be typed, ID stands for the item.
	add := func(what string, who domain.ActorID, when time.Time, text string, do ...string) {
		for i := range do {
			do[i] = "dits work " + strings.Replace(do[i], "ID", at.ID, 1)
		}
		out = append(out, need{at, what, pr.name(who), when, text, do})
	}
	asked := false
	for _, r := range wi.Reviews {
		if r.Verdict == "" {
			asked = true
			add("Review wanted", r.RequestedBy, r.RequestedAt, r.Scope, "review-complete ID --verdict approve", `review-complete ID --verdict request_changes --comment "…"`)
		}
	}
	for _, e := range wi.Evals {
		if e.Verdict == "" {
			asked = true
			since := e.Timestamp
			if e.RequestedAt != nil {
				since = *e.RequestedAt
			}
			add("Eval wanted", e.RequestedBy, since, e.Scope, "eval-complete ID --eval-id "+string(e.EvalID)+" --verdict pass", "eval-complete ID --eval-id "+string(e.EvalID)+` --verdict fail --summary "…"`)
		}
	}
	for _, p := range wi.Plans {
		if p.Status == domain.DecisionPending {
			add("Plan to decide on", p.ProposedBy, p.ProposedAt, p.Summary, "plan-accept ID", `plan-reject ID --reason "…"`)
		}
	}
	for _, h := range wi.Handoffs {
		if h.Status == domain.DecisionPending {
			add("Handoff to "+pr.name(h.To), h.From, h.OfferedAt, h.Context, "handoff-accept ID", `handoff-reject ID --reason "…"`)
		}
	}
	if wi.LeaseHolder != nil {
		return out
	}
	switch a := wi.Interrupted(); {
	case wi.Blocked:
		add("Blocked", "", wi.UpdatedAt, wi.BlockedReason, "unblock ID")
		out[len(out)-1].Who = ""
	case wi.FailedAttempt != nil:
		for _, a := range wi.Attempts {
			if a.AttemptID == *wi.FailedAttempt {
				add("Failed for good", a.ActorID, wi.UpdatedAt, a.Summary, "reopen ID", "close ID")
			}
		}
	case wi.CompletedAttempt != nil && !asked:
		do := "close ID"
		if pr.q.ApprovalsNeeded(wi) > 0 {
			do = `review ID "what to check"`
		}
		for _, a := range wi.Attempts {
			if a.AttemptID == *wi.CompletedAttempt {
				add("Done, but not closed", a.ActorID, wi.UpdatedAt, a.Summary, do, "reopen ID")
			}
		}
	case a != nil:
		at, last := heard(wi, a)
		add("Interrupted", a.ActorID, at, last.Summary, "lease ID")
	}
	return out
}
