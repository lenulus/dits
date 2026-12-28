package domain

import (
	"container/heap"
	"errors"
)

// ErrCycle means that events name each other as parents in a circle, so that
// none of them can have come first. No honest client makes such events.
var ErrCycle = errors.New("events follow each other in a circle")

// CausalOrder returns events with parents before children. Between events that
// don't follow each other, the earlier one comes first, or the lower ID.
//
// Every event is returned, those in a circle too: the earliest of what is left
// then goes first. CheckAcyclic tells if there is a circle.
func CausalOrder(events []Event) []Event {
	ordered, _ := causalOrder(events)
	return ordered
}

// CheckAcyclic returns ErrCycle if events follow each other in a circle.
func CheckAcyclic(events []Event) error {
	if _, circular := causalOrder(events); circular {
		return ErrCycle
	}
	return nil
}

func causalOrder(events []Event) (ordered []Event, circular bool) {
	at := make(map[EventID]int, len(events))
	for i := range events {
		at[events[i].ID] = i
	}
	children := make([][]int, len(events))
	waitsFor := make([]int, len(events)) // parents not yet returned
	for id, i := range at {
		for _, parent := range events[i].ParentEventIDs {
			if p, ok := at[parent]; ok {
				children[p] = append(children[p], at[id])
				waitsFor[i]++
			}
		}
	}

	free := &earliest{events: events}
	for _, i := range at {
		if waitsFor[i] == 0 {
			free.at = append(free.at, i)
		}
	}
	heap.Init(free)

	ordered = make([]Event, 0, len(at))
	done := make([]bool, len(events))
	for len(ordered) < len(at) {
		if free.Len() == 0 {
			circular = true
			first := -1
			for _, i := range at {
				if !done[i] && (first < 0 || free.before(i, first)) {
					first = i
				}
			}
			heap.Push(free, first)
		}
		i := heap.Pop(free).(int)
		if done[i] {
			continue
		}
		done[i] = true
		ordered = append(ordered, events[i])
		for _, child := range children[i] {
			if waitsFor[child]--; waitsFor[child] == 0 && !done[child] {
				heap.Push(free, child)
			}
		}
	}
	return ordered, circular
}

// earliest is a heap of indexes of events.
type earliest struct {
	events []Event
	at     []int
}

func (h *earliest) before(i, j int) bool {
	a, b := &h.events[i], &h.events[j]
	if !a.Timestamp.Equal(b.Timestamp) {
		return a.Timestamp.Before(b.Timestamp)
	}
	return a.ID < b.ID
}

func (h *earliest) Len() int           { return len(h.at) }
func (h *earliest) Less(i, j int) bool { return h.before(h.at[i], h.at[j]) }
func (h *earliest) Swap(i, j int)      { h.at[i], h.at[j] = h.at[j], h.at[i] }
func (h *earliest) Push(x any)         { h.at = append(h.at, x.(int)) }
func (h *earliest) Pop() any {
	last := h.at[len(h.at)-1]
	h.at = h.at[:len(h.at)-1]
	return last
}

// Heads returns the DAG tip events (events that are not a parent of any other event in the set).
func Heads(events []Event) []EventID {
	eventSet := make(map[EventID]struct{}, len(events))
	for _, e := range events {
		eventSet[e.ID] = struct{}{}
	}

	isParent := make(map[EventID]struct{})
	for _, e := range events {
		for _, pid := range e.ParentEventIDs {
			if _, ok := eventSet[pid]; ok {
				isParent[pid] = struct{}{}
			}
		}
	}

	var heads []EventID
	for _, e := range events {
		if _, ok := isParent[e.ID]; !ok {
			heads = append(heads, e.ID)
		}
	}
	return heads
}
