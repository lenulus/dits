package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// counting counts queries.
type counting struct {
	querier
	n int
}

func (c *counting) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.n++
	return c.querier.QueryContext(ctx, query, args...)
}

func TestListingTakesTheSameQueriesForAnyNumberOfItems(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "s.db"))
	require.NoError(t, err)
	defer s.Close()
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	add := func(i int) domain.WorkItem {
		wi := domain.WorkItem{ID: domain.WorkItemID(fmt.Sprintf("wrk_%d", i)), Title: "x", Labels: []string{fmt.Sprintf("l%d", i), "all"},
			CreatedAt: t0, UpdatedAt: t0, Comments: []domain.Comment{{EventID: domain.EventID(fmt.Sprintf("evt_%d", i)), Body: fmt.Sprint(i), Timestamp: t0}}}
		require.NoError(t, s.UpsertWorkItem(ctx, &wi))
		return wi
	}
	list := func() ([]domain.WorkItem, int) {
		c := &counting{querier: s.q}
		items, err := (&Store{db: s.db, q: c}).ListWorkItems(ctx, store.WorkItemFilter{Label: "all"})
		require.NoError(t, err)
		return items, c.n
	}
	add(0)
	_, one := list()
	for i := 1; i < 50; i++ {
		add(i)
	}
	items, many := list()
	assert.Equal(t, one, many)
	require.Len(t, items, 50)
	for _, wi := range items { // each got its own
		require.Len(t, wi.Comments, 1)
		assert.Equal(t, string(wi.ID), "wrk_"+wi.Comments[0].Body)
		assert.Contains(t, wi.Labels, "l"+wi.Comments[0].Body)
		assert.NotNil(t, wi.Evals)
	}

	var events []domain.Event
	for i := range 20 {
		events = append(events, domain.Event{ID: domain.EventID(fmt.Sprintf("e%02d", i)), WorkItemID: "wrk_0", Type: "x", Payload: []byte("{}"), Timestamp: t0})
	}
	events[19].ParentEventIDs = []domain.EventID{"e03", "e01", "e02"}
	require.NoError(t, s.AppendEvents(ctx, events))
	c := &counting{querier: s.q}
	got, err := (&Store{db: s.db, q: c}).GetEventsForWorkItem(ctx, "wrk_0")
	require.NoError(t, err)
	assert.Equal(t, 2, c.n)
	require.Len(t, got, 20)
	assert.Equal(t, []domain.EventID{"e01", "e02", "e03"}, got[19].ParentEventIDs)
}

func TestClaimedByLeavesOutExpiredLeases(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "s.db"))
	require.NoError(t, err)
	defer s.Close()
	me := domain.ActorID("actor_me")
	for id, until := range map[domain.WorkItemID]time.Time{"wrk_now": time.Now().Add(time.Hour), "wrk_past": time.Now().Add(-time.Hour)} {
		require.NoError(t, s.UpsertWorkItem(ctx, &domain.WorkItem{ID: id, LeaseHolder: &me, LeaseExpiresAt: &until}))
	}
	items, err := s.ListWorkItems(ctx, store.WorkItemFilter{ClaimedBy: me})
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, domain.WorkItemID("wrk_now"), items[0].ID)
}
