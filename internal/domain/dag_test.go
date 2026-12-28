package domain

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCausalOrder_Linear(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	events := []Event{
		{ID: "evt_C", WorkItemID: "wrk_1", ParentEventIDs: []EventID{"evt_B"}, Timestamp: t0.Add(2 * time.Second)},
		{ID: "evt_A", WorkItemID: "wrk_1", ParentEventIDs: nil, Timestamp: t0},
		{ID: "evt_B", WorkItemID: "wrk_1", ParentEventIDs: []EventID{"evt_A"}, Timestamp: t0.Add(1 * time.Second)},
	}

	ordered := CausalOrder(events)
	require.Len(t, ordered, 3)
	assert.Equal(t, EventID("evt_A"), ordered[0].ID)
	assert.Equal(t, EventID("evt_B"), ordered[1].ID)
	assert.Equal(t, EventID("evt_C"), ordered[2].ID)
}

func TestCausalOrder_Diamond(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	events := []Event{
		{ID: "evt_D", WorkItemID: "wrk_1", ParentEventIDs: []EventID{"evt_B", "evt_C"}, Timestamp: t0.Add(3 * time.Second)},
		{ID: "evt_B", WorkItemID: "wrk_1", ParentEventIDs: []EventID{"evt_A"}, Timestamp: t0.Add(1 * time.Second)},
		{ID: "evt_C", WorkItemID: "wrk_1", ParentEventIDs: []EventID{"evt_A"}, Timestamp: t0.Add(2 * time.Second)},
		{ID: "evt_A", WorkItemID: "wrk_1", ParentEventIDs: nil, Timestamp: t0},
	}

	ordered := CausalOrder(events)
	require.Len(t, ordered, 4)
	assert.Equal(t, EventID("evt_A"), ordered[0].ID)
	assert.Equal(t, EventID("evt_B"), ordered[1].ID)
	assert.Equal(t, EventID("evt_C"), ordered[2].ID)
	assert.Equal(t, EventID("evt_D"), ordered[3].ID)
}

func TestCausalOrder_ConcurrentTiebreak(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	events := []Event{
		{ID: "evt_Z", WorkItemID: "wrk_1", ParentEventIDs: []EventID{"evt_A"}, Timestamp: t0.Add(1 * time.Second)},
		{ID: "evt_A", WorkItemID: "wrk_1", ParentEventIDs: nil, Timestamp: t0},
		{ID: "evt_M", WorkItemID: "wrk_1", ParentEventIDs: []EventID{"evt_A"}, Timestamp: t0.Add(1 * time.Second)},
	}

	ordered := CausalOrder(events)
	require.Len(t, ordered, 3)
	assert.Equal(t, EventID("evt_A"), ordered[0].ID)
	assert.Equal(t, EventID("evt_M"), ordered[1].ID)
	assert.Equal(t, EventID("evt_Z"), ordered[2].ID)
}

func TestCausalOrder_Empty(t *testing.T) {
	assert.Empty(t, CausalOrder(nil))
}

func TestCausalOrder_Single(t *testing.T) {
	events := []Event{{ID: "evt_A", WorkItemID: "wrk_1", Timestamp: time.Now()}}
	ordered := CausalOrder(events)
	require.Len(t, ordered, 1)
	assert.Equal(t, EventID("evt_A"), ordered[0].ID)
}

func TestHeads_Linear(t *testing.T) {
	events := []Event{
		{ID: "evt_A", ParentEventIDs: nil},
		{ID: "evt_B", ParentEventIDs: []EventID{"evt_A"}},
		{ID: "evt_C", ParentEventIDs: []EventID{"evt_B"}},
	}
	heads := Heads(events)
	assert.Equal(t, []EventID{"evt_C"}, heads)
}

func TestHeads_Diamond(t *testing.T) {
	events := []Event{
		{ID: "evt_A", ParentEventIDs: nil},
		{ID: "evt_B", ParentEventIDs: []EventID{"evt_A"}},
		{ID: "evt_C", ParentEventIDs: []EventID{"evt_A"}},
		{ID: "evt_D", ParentEventIDs: []EventID{"evt_B", "evt_C"}},
	}
	heads := Heads(events)
	assert.Equal(t, []EventID{"evt_D"}, heads)
}

func TestHeads_Diverged(t *testing.T) {
	events := []Event{
		{ID: "evt_A", ParentEventIDs: nil},
		{ID: "evt_B", ParentEventIDs: []EventID{"evt_A"}},
		{ID: "evt_C", ParentEventIDs: []EventID{"evt_A"}},
	}
	heads := Heads(events)
	assert.ElementsMatch(t, []EventID{"evt_B", "evt_C"}, heads)
}

func TestCausalOrder_Circles(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	event := func(id string, minute int, parents ...EventID) Event {
		return Event{ID: EventID(id), Timestamp: t0.Add(time.Duration(minute) * time.Minute), ParentEventIDs: parents}
	}
	order := func(events []Event) string {
		var ids string
		for _, e := range CausalOrder(events) {
			ids += string(e.ID)
		}
		return ids
	}
	line := []Event{event("a", 0), event("b", 1, "a"), event("c", 2, "b", "elsewhere")}
	assert.NoError(t, CheckAcyclic(line))
	circle := []Event{event("e", 4, "d"), event("d", 3, "c"), event("c", 2, "b"), event("b", 5, "a", "d"), event("a", 0), event("s", 1, "s")}
	assert.ErrorIs(t, CheckAcyclic(circle), ErrCycle)
	assert.Equal(t, "ascdeb", order(circle), "every event, once")
	slices.Reverse(circle)
	assert.Equal(t, "ascdeb", order(circle), "whatever the order they came in")
}

func TestCausalOrder_ManyBranches(t *testing.T) {
	const n = 50_000 // sorting what is left at each step would take far too long
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	events := make([]Event, 0, n)
	for i := range n {
		events = append(events, Event{ID: EventID(fmt.Sprintf("%06d", i)), Timestamp: t0.Add(time.Duration(n-i) * time.Second)})
	}
	start := time.Now()
	ordered := CausalOrder(events)
	assert.Less(t, time.Since(start), 10*time.Second)
	assert.Len(t, ordered, n)
	assert.Equal(t, EventID("049999"), ordered[0].ID)
}
