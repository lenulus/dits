package sync_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/store/sqlite"
	dsync "github.com/lenulus/dits/internal/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// exchange syncs over JSON, as over the network, and returns how much was sent.
func exchange(c syncClient, server *sqlite.Store) (bytes int, short bool) {
	c.t.Helper()
	ctx := context.Background()
	for {
		req, err := dsync.NewEngine(c.db).BuildSyncRequest(ctx, c.node, "TEST", "server")
		require.NoError(c.t, err)
		out, err := json.Marshal(req)
		require.NoError(c.t, err)
		resp, err := dsync.NewEngine(server).HandleSync(ctx, *req)
		require.NoError(c.t, err)
		if resp.Forgotten {
			require.NotNil(c.t, req.Agreed, "a full request always works")
			require.NoError(c.t, dsync.NewEngine(c.db).Restart(ctx, "server", resp))
			continue
		}
		in, err := json.Marshal(resp)
		require.NoError(c.t, err)
		var got dsync.SyncResponse
		require.NoError(c.t, json.Unmarshal(in, &got))
		require.NoError(c.t, dsync.NewEngine(c.db).ApplySync(ctx, &got, "server"))
		return len(out) + len(in), req.Agreed != nil
	}
}

func same(t *testing.T, server *sqlite.Store, clients ...syncClient) {
	t.Helper()
	ctx := context.Background()
	heads, err := server.GetAllHeads(ctx)
	require.NoError(t, err)
	names, err := server.GetActorNames(ctx)
	require.NoError(t, err)
	for _, c := range clients {
		got, err := c.db.GetAllHeads(ctx)
		require.NoError(t, err)
		assert.ElementsMatch(t, heads, got, c.node)
		remote, err := c.db.GetRemoteHeads(ctx, "server")
		require.NoError(t, err)
		assert.ElementsMatch(t, heads, remote, c.node)
		assert.Equal(t, sharedIDs(t, server), sharedIDs(t, c.db), c.node)
		gotNames, err := c.db.GetActorNames(ctx)
		require.NoError(t, err)
		assert.ElementsMatch(t, names, gotNames, c.node)
	}
}

func TestSyncsDoNotGrowWithTheProject(t *testing.T) {
	server := setupDB(t, "server")
	a, b := syncClient{t, setupDB(t, "a"), "a"}, syncClient{t, setupDB(t, "b"), "b"}
	quiet := func() int {
		exchange(a, server)
		n, short := exchange(a, server)
		assert.True(t, short)
		return n
	}
	a.create("wrk_first", time.Now())
	small := quiet()
	for i := range 200 {
		a.create(domain.WorkItemID(fmt.Sprintf("wrk_%03d", i)), time.Now())
	}
	assert.InDelta(t, small, quiet(), 10, "bytes for a sync without changes")

	// One more item costs the same too, on both sides.
	exchange(b, server)
	b.create("wrk_new", time.Now())
	n, short := exchange(b, server)
	assert.True(t, short)
	assert.Less(t, n, small+2000)
	n, _ = exchange(a, server)
	assert.Less(t, n, small+2000)
	same(t, server, a, b)
}

func TestSyncsRecoverWhenTheSidesRememberDifferently(t *testing.T) {
	ctx := context.Background()
	server := setupDB(t, "server")
	a, b := syncClient{t, setupDB(t, "a"), "a"}, syncClient{t, setupDB(t, "b"), "b"}
	alice := newIdentity(t)
	a.create("wrk_1", time.Now())
	exchange(a, server)
	exchange(b, server)

	// The answer is lost.
	a.create("wrk_2", time.Now())
	a.request(server)
	b.create("wrk_3", time.Now())
	exchange(b, server)
	_, short := exchange(a, server)
	assert.False(t, short)
	exchange(b, server)
	same(t, server, a, b)

	// Two processes of one project sync at once.
	a.chain("wrk_1", 1)
	first := a.request(server)
	exchange(b, server)
	b.chain("wrk_2", 1)
	exchange(b, server)
	exchange(a, server)
	require.NoError(t, dsync.NewEngine(a.db).ApplySync(ctx, first, "server"))
	exchange(a, server)
	same(t, server, a, b)

	// A client has a wrong short ID, and someone chose a name.
	_, err := a.db.ApplySharedIDs(ctx, map[domain.WorkItemID]domain.SharedID{"wrk_1": "TEST-77"})
	require.NoError(t, err)
	name, err := alice.SignName("alice", time.Now())
	require.NoError(t, err)
	require.NoError(t, b.db.SaveActorName(ctx, name))
	exchange(b, server)
	exchange(a, server)
	same(t, server, a, b)
	_, short = exchange(a, server)
	assert.True(t, short)

	// The server starts again from nothing.
	fresh := setupDB(t, "fresh")
	exchange(a, fresh)
	exchange(b, fresh)
	same(t, fresh, a, b)
	all, err := fresh.GetAllHeads(ctx)
	require.NoError(t, err)
	assert.Len(t, all, 3)
}
