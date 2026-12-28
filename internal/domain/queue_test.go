package domain

import (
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
