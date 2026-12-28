package domain

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func readyWorkItem() *WorkItem {
	return &WorkItem{
		ID: "wrk_001", Kind: "task", Status: "open", Priority: "medium",
		Labels: []string{}, Assignees: []ActorID{}, Comments: []Comment{},
		Artifacts: []Artifact{}, Relations: []Relation{}, Checkpoints: []Checkpoint{},
		Observations: []Observation{}, Findings: []Finding{}, Evals: []Eval{},
		Outcomes: []Outcome{},
		Attempts: []ExecutionAttempt{},
	}
}

var openStatuses = []string{"open", "pending"}

func TestIsReady_OpenUnleasedUnblocked(t *testing.T) {
	wi := readyWorkItem()
	assert.True(t, IsReady(wi, openStatuses))
}

func TestIsReady_Blocked(t *testing.T) {
	wi := readyWorkItem()
	wi.Blocked = true
	assert.False(t, IsReady(wi, openStatuses))
}

func TestIsReady_Leased(t *testing.T) {
	wi := readyWorkItem()
	a := ActorID("actor_a")
	wi.LeaseHolder = &a
	assert.False(t, IsReady(wi, openStatuses))
}

// An attempt still running without a lease was cut off: someone must be able to
// find the item and carry on.
func TestIsReady_InterruptedAttempt(t *testing.T) {
	wi := readyWorkItem()
	wi.Attempts = []ExecutionAttempt{
		{AttemptID: "atp_001", Status: "running", Authoritative: true},
	}
	assert.True(t, IsReady(wi, openStatuses))
}

func TestIsReady_CompletedAttempt(t *testing.T) {
	wi := readyWorkItem()
	wi.Attempts = []ExecutionAttempt{
		{AttemptID: "atp_001", Status: "completed", Authoritative: true},
	}
	assert.True(t, IsReady(wi, openStatuses), "sent back for rework")

	id := AttemptID("atp_001")
	wi.CompletedAttempt = &id
	assert.False(t, IsReady(wi, openStatuses), "result stands")
}

// TestReadiness_AfterCompletion drives readiness through the reducer. Each case
// starts from an item whose attempt atp_1 completed and lease was released.
func TestReadiness_AfterCompletion(t *testing.T) {
	type step struct {
		typ     EventType
		payload any
	}
	eval := func(verdict, kind, ref string) step {
		return step{EventWorkEvalCompleted, EvalCompletedPayload{EvalID: "evl", Verdict: verdict, SubjectKind: kind, SubjectRef: ref}}
	}
	retain := func(kind, ref string) step {
		return step{EventWorkOutcomeRetained, OutcomeRetainedPayload{SubjectKind: kind, SubjectRef: ref}}
	}
	discard := func(kind, ref string) step {
		return step{EventWorkOutcomeDiscarded, OutcomeDiscardedPayload{SubjectKind: kind, SubjectRef: ref}}
	}
	start := func(id AttemptID) step {
		return step{EventWorkExecutionStarted, ExecutionStartedPayload{AttemptID: id}}
	}
	complete := func(id AttemptID) step {
		return step{EventWorkExecutionCompleted, ExecutionCompletedPayload{AttemptID: id}}
	}
	fail := func(id AttemptID, retryable bool) step {
		return step{EventWorkExecutionFailed, ExecutionFailedPayload{AttemptID: id, Retryable: retryable}}
	}
	abandon := func(id AttemptID) step {
		return step{EventWorkExecutionAbandoned, ExecutionAbandonedPayload{AttemptID: id}}
	}
	reopen := step{EventWorkReopened, struct{}{}}

	cases := []struct {
		name  string
		steps []step
		ready bool
	}{
		{"completed", nil, false},
		{"eval requested", []step{{EventWorkEvalRequested, EvalRequestedPayload{EvalID: "evl"}}}, false},
		{"eval pass", []step{eval("pass", "attempt", "atp_1")}, false},
		{"eval fail", []step{eval("fail", "attempt", "atp_1")}, true},
		{"eval partial", []step{eval("partial", "attempt", "atp_1")}, true},
		{"eval fail without subject", []step{eval("fail", "", "")}, true},
		{"artifact eval fail", []step{eval("fail", "artifact", "art_1")}, true},
		{"finding eval fail", []step{eval("fail", "finding", "f")}, false},
		{"other attempt eval fail", []step{eval("fail", "attempt", "atp_0")}, false},
		{"fail overturned by pass", []step{eval("fail", "attempt", "atp_1"), eval("pass", "attempt", "atp_1")}, false},
		{"fail overturned by retain", []step{eval("fail", "attempt", "atp_1"), retain("artifact", "art_1")}, false},
		{"discarded", []step{discard("attempt", "atp_1")}, true},
		{"retained", []step{retain("attempt", "atp_1")}, false},
		{"retained then discarded", []step{retain("artifact", "a"), discard("artifact", "a")}, true},
		{"candidate selection", []step{retain("artifact", "b"), discard("artifact", "a")}, false},
		{"candidate selection, discard first", []step{discard("artifact", "a"), retain("artifact", "b")}, false},
		{"reopened", []step{reopen}, true},
		{"status set open", []step{{EventWorkStatusSet, StatusSetPayload{To: "open"}}}, true},
		{"commented", []step{{EventWorkCommented, CommentPayload{Body: "x"}}}, false},
		{"rework interrupted", []step{eval("fail", "attempt", "atp_1"), start("atp_2")}, true},
		{"rework failed, retryable", []step{reopen, start("atp_2"), fail("atp_2", true)}, true},
		{"rework failed for good", []step{reopen, start("atp_2"), fail("atp_2", false)}, false},
		{"failed for good, reopened", []step{reopen, start("atp_2"), fail("atp_2", false), reopen}, true},
		{"failed for good, status set", []step{reopen, start("atp_2"), fail("atp_2", false), {EventWorkStatusSet, StatusSetPayload{To: "open"}}}, true},
		{"failed for good, then retryable", []step{reopen, start("atp_2"), fail("atp_2", false), start("atp_3"), fail("atp_3", true)}, true},
		{"failed for good, retry abandoned", []step{reopen, start("atp_2"), fail("atp_2", false), start("atp_3"), abandon("atp_3")}, false},
		{"rework completed", []step{eval("fail", "attempt", "atp_1"), start("atp_2"), complete("atp_2")}, false},
		{"stale retain does not shield rework", []step{
			retain("artifact", "v1"), reopen, start("atp_2"), complete("atp_2"), discard("artifact", "v2"),
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			steps := append([]step{
				{EventWorkCreated, WorkCreatedPayload{Title: "t", Kind: "task"}},
				start("atp_1"), complete("atp_1"),
			}, tc.steps...)
			var events []Event
			for i, s := range steps {
				e := Event{
					ID: EventID(fmt.Sprintf("evt_%03d", i)), WorkItemID: "wrk_1", Type: s.typ, ActorID: "actor_a",
					Timestamp: time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC), Payload: MustMarshalPayload(s.payload),
				}
				if i > 0 {
					e.ParentEventIDs = []EventID{events[i-1].ID}
				}
				events = append(events, e)
			}
			wi, err := Reduce(CausalOrder(events))
			assert.NoError(t, err)
			assert.Equal(t, tc.ready, IsReady(wi, openStatuses))
		})
	}
}

func TestIsReady_ClosedStatusNotReady(t *testing.T) {
	wi := readyWorkItem()
	wi.Status = "closed"
	assert.False(t, IsReady(wi, openStatuses))
}

func TestIsReady_NilWorkItem(t *testing.T) {
	assert.False(t, IsReady(nil, openStatuses))
}

func TestIsReady_NonAuthoritativeRunningOK(t *testing.T) {
	// Non-authoritative running attempt should not block readiness.
	wi := readyWorkItem()
	wi.Attempts = []ExecutionAttempt{
		{AttemptID: "atp_001", Status: "running", Authoritative: false},
	}
	assert.True(t, IsReady(wi, openStatuses))
}
