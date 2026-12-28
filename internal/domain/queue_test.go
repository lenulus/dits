package domain

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestQueue(t *testing.T) {
	cfg := DefaultMetaConfig("T")
	meta := &cfg
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	item := func(n int, id, priority string, rels ...Relation) WorkItem {
		return WorkItem{ID: WorkItemID(id), Kind: "task", Status: "open", Priority: priority,
			CreatedAt: start.Add(time.Duration(n) * time.Minute), Relations: rels}
	}
	items := []WorkItem{
		item(0, "parent", "critical"),
		item(1, "first", "medium", Relation{"child_of", "parent"}, Relation{"depends_on", "gone"}),
		item(2, "needs-first", "high", Relation{"child_of", "parent"}, Relation{"depends_on", "first"}),
		item(3, "blocked-by-relation", "high"),
		item(4, "blocker", "medium", Relation{"blocks", "blocked-by-relation"}, Relation{"relates_to", "first"}),
		item(5, "urgent", "critical", Relation{"depends_on", "urgent"}),
		item(6, "old-low", "low"),
	}
	ready := func() []string {
		var ids []string
		for _, wi := range NewQueue(items, meta).Ready(items) {
			ids = append(ids, string(wi.ID))
		}
		return ids
	}
	assert.Equal(t, []string{"urgent", "first", "blocker", "old-low"}, ready())

	items[1].Status, items[4].Status = "closed", "closed"
	assert.Equal(t, []string{"urgent", "needs-first", "blocked-by-relation", "old-low"}, ready())

	// A parent comes up once its children are done.
	items[2].Status = "closed"
	assert.Equal(t, "parent", ready()[0])
}

func TestReadyPutsWhatHoldsOthersUpFirst(t *testing.T) {
	cfg := DefaultMetaConfig("T")
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	item := func(n int, id, priority string, on ...WorkItemID) WorkItem {
		wi := WorkItem{ID: WorkItemID(id), Kind: "task", Status: "open", Priority: priority, CreatedAt: start.Add(time.Duration(n) * time.Minute)}
		for _, o := range on {
			wi.Relations = append(wi.Relations, Relation{"depends_on", o})
		}
		return wi
	}
	items := []WorkItem{
		item(0, "alone", "medium"),
		item(1, "holds-up-one", "medium"),
		item(2, "holds-up-critical", "low"),
		item(3, "high", "high"),
		item(4, "x", "low", "holds-up-one"),
		item(5, "y", "low", "holds-up-critical", "z"),
		item(6, "z", "critical", "y"), // a cycle must not hang
	}
	var ids []string
	for _, wi := range NewQueue(items, &cfg).Ready(items) {
		ids = append(ids, string(wi.ID))
	}
	assert.Equal(t, []string{"holds-up-critical", "high", "holds-up-one", "alone"}, ids)
}

func TestIsDoneFollowsTheKindsWorkflow(t *testing.T) {
	cfg := DefaultMetaConfig("T")
	meta := &cfg
	for status, want := range map[string]bool{"pending": false, "active": false, "completed": true, "failed": true} {
		assert.Equal(t, want, meta.IsDone(&WorkItem{Kind: "execution", Status: status}), status)
	}
}

func TestReadyFor(t *testing.T) {
	cfg := DefaultMetaConfig("P")
	item := func(id string, change func(*WorkItem)) WorkItem {
		wi := WorkItem{ID: WorkItemID(id), Kind: "task", Status: "open", Priority: "medium"}
		if change != nil {
			change(&wi)
		}
		return wi
	}
	running := func(by ActorID) func(*WorkItem) {
		return func(wi *WorkItem) {
			id := AttemptID("atp_" + string(wi.ID))
			wi.CurrentAttempt = &id
			wi.Attempts = []ExecutionAttempt{{AttemptID: id, ActorID: by}}
		}
	}
	items := []WorkItem{
		item("free", nil),
		item("urgent", func(wi *WorkItem) { wi.Priority = "critical" }),
		item("theirs", func(wi *WorkItem) { wi.Assignees = []ActorID{"other"}; wi.Priority = "critical" }),
		item("handed over", func(wi *WorkItem) { wi.Handoffs = []Handoff{{To: "other", Status: DecisionPending}} }),
		item("both", func(wi *WorkItem) { wi.Assignees = []ActorID{"other", "me"} }),
		item("their interrupted", running("other")),
		item("my interrupted", running("me")),
	}
	var got []string
	for _, wi := range NewQueue(items, &cfg).ReadyFor("me", items) {
		got = append(got, string(wi.ID))
	}
	want := []string{"my interrupted", "both", "urgent", "free", "their interrupted"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestIsOpenFollowsTheKindsWorkflow(t *testing.T) {
	status := func(slug, category string) WorkflowStatus { return WorkflowStatus{Slug: slug, Category: category} }
	meta := &MetaConfig{
		WorkKinds: []WorkKind{{Slug: "task", WorkflowSlug: "a"}, {Slug: "run", WorkflowSlug: "b"}},
		Workflows: []Workflow{
			{Slug: "a", Statuses: []WorkflowStatus{status("open", "open"), status("waiting", "open"), status("closed", "done")}},
			{Slug: "b", Statuses: []WorkflowStatus{status("queued", "open"), status("waiting", "in_progress")}},
		},
	}
	for _, tc := range []struct {
		kind, status string
		want         bool
	}{
		{"task", "waiting", true},
		{"run", "waiting", false}, // open only for tasks
		{"run", "queued", true},
		{"run", "open", true}, // not in its workflow
		{"run", "closed", false},
		{"other", "waiting", true},
		{"other", "nonsense", false},
	} {
		if got := meta.IsOpen(&WorkItem{Kind: tc.kind, Status: tc.status}); got != tc.want {
			t.Errorf("%s %s: open %v, want %v", tc.kind, tc.status, got, tc.want)
		}
	}
	if !(&MetaConfig{}).IsOpen(&WorkItem{Status: "x"}) {
		t.Error("without workflows, everything is open")
	}
}

func TestRequestedEvalsWaitForAVerdict(t *testing.T) {
	event := func(id string, etype EventType, actor ActorID, payload any) Event {
		return Event{ID: EventID(id), WorkItemID: "wrk_1", Type: etype, ActorID: actor, Timestamp: time.Date(2026, 1, 1, 0, 0, len(id), 0, time.UTC), Payload: MustMarshalPayload(payload)}
	}
	events := []Event{
		event("1", EventWorkCreated, "worker", WorkCreatedPayload{Title: "x", Kind: "task"}),
		event("22", EventWorkEvalRequested, "worker", EvalRequestedPayload{EvalID: "evl_1", Scope: "speed", SubjectKind: "attempt", SubjectRef: "att_1", RubricRef: "speed.md"}),
	}
	wi, err := Reduce(events)
	if err != nil {
		t.Fatal(err)
	}
	asks := func(me ActorID) []Ask { return NewQueue([]WorkItem{*wi}, &MetaConfig{}).Asks(me) }
	if got := asks("worker"); len(got) != 0 {
		t.Errorf("the one who asked has nothing to answer: %+v", got)
	}
	got := asks("judge")
	if len(got) != 1 || got[0].Kind != "eval" || got[0].ID != "evl_1" || got[0].Text != "speed" || got[0].Body != "Subject: attempt att_1\nRubric: speed.md" {
		t.Fatalf("asks: %+v", got)
	}

	// The verdict takes the request's place, and a second one is kept as well.
	events = append(events,
		event("333", EventWorkEvalCompleted, "judge", EvalCompletedPayload{EvalID: "evl_1", Verdict: "pass"}),
		event("4444", EventWorkEvalCompleted, "other", EvalCompletedPayload{EvalID: "evl_1", Verdict: "fail"}))
	if wi, err = Reduce(events); err != nil {
		t.Fatal(err)
	}
	if len(asks("judge")) != 0 || len(wi.Evals) != 2 {
		t.Fatalf("evals: %+v", wi.Evals)
	}
	if e := wi.Evals[0]; e.Verdict != "pass" || e.EventID != "333" || e.Scope != "speed" || e.RequestedBy != "worker" || e.SubjectRef != "att_1" || e.RubricRef != "speed.md" {
		t.Errorf("eval: %+v", e)
	}
}
