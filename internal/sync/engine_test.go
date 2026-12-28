package sync_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lenulus/dits/internal/crypto"
	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/store"
	"github.com/lenulus/dits/internal/store/sqlite"
	dsync "github.com/lenulus/dits/internal/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupDB(t *testing.T, name string) *sqlite.Store {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, name+".db"))
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	// Init meta.
	meta := domain.DefaultMetaConfig("TEST")
	require.NoError(t, db.SaveMeta(context.Background(), &meta))
	return db
}

func createWorkItemEvent(workItemID domain.WorkItemID, title string, actor domain.ActorID, ts time.Time) domain.Event {
	return domain.Event{
		ID:         domain.NewEventID(),
		WorkItemID: workItemID,
		Type:       domain.EventWorkCreated,
		ActorID:    actor,
		Timestamp:  ts,
		Payload:    domain.MustMarshalPayload(domain.WorkCreatedPayload{Title: title, Kind: "task"}),
	}
}

func commentEvent(workItemID domain.WorkItemID, parents []domain.EventID, body string, actor domain.ActorID, ts time.Time) domain.Event {
	return domain.Event{
		ID:             domain.NewEventID(),
		WorkItemID:     workItemID,
		Type:           domain.EventWorkCommented,
		ParentEventIDs: parents,
		ActorID:        actor,
		Timestamp:      ts,
		Payload:        domain.MustMarshalPayload(domain.CommentPayload{Body: body}),
	}
}

func titleEvent(workItemID domain.WorkItemID, parents []domain.EventID, title string, actor domain.ActorID, ts time.Time) domain.Event {
	return domain.Event{
		ID:             domain.NewEventID(),
		WorkItemID:     workItemID,
		Type:           domain.EventWorkTitleSet,
		ParentEventIDs: parents,
		ActorID:        actor,
		Timestamp:      ts,
		Payload:        domain.MustMarshalPayload(domain.TitleSetPayload{Title: title}),
	}
}

func materialize(t *testing.T, db *sqlite.Store, workItemID domain.WorkItemID) *domain.WorkItem {
	t.Helper()
	ctx := context.Background()
	events, err := db.GetEventsForWorkItem(ctx, workItemID)
	require.NoError(t, err)
	ordered := domain.CausalOrder(events)
	wi, err := domain.Reduce(ordered)
	require.NoError(t, err)

	existing, _ := db.GetWorkItem(ctx, workItemID)
	if existing != nil && existing.SharedID != "" {
		wi.SharedID = existing.SharedID
	}

	require.NoError(t, db.UpsertWorkItem(ctx, wi))
	return wi
}

func TestSync_BasicPushPull(t *testing.T) {
	ctx := context.Background()
	serverDB := setupDB(t, "server")
	clientDB := setupDB(t, "client")

	serverEngine := dsync.NewEngine(serverDB)
	clientEngine := dsync.NewEngine(clientDB)

	clientNode := domain.NodeID("client-1")
	serverNode := domain.NodeID("server")
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)

	// Client creates a work item locally.
	wiID := domain.WorkItemID("wrk_test_001")
	evt := createWorkItemEvent(wiID, "Fix login", "actor_alice", t0)
	require.NoError(t, clientDB.AppendEvents(ctx, []domain.Event{evt}))
	materialize(t, clientDB, wiID)
	clientDB.AllocateSharedID(ctx, wiID, "TEST")

	// Client builds sync request and sends to server.
	req, err := clientEngine.BuildSyncRequest(ctx, clientNode, "TEST", serverNode)
	require.NoError(t, err)
	assert.Len(t, req.Events, 1)

	// Server processes.
	resp, err := serverEngine.HandleSync(ctx, *req)
	require.NoError(t, err)
	assert.Len(t, resp.Events, 0)

	// Server should now have the work item.
	serverWI, err := serverDB.GetWorkItem(ctx, wiID)
	require.NoError(t, err)
	require.NotNil(t, serverWI)
	assert.Equal(t, "Fix login", serverWI.Title)

	// Client applies response.
	require.NoError(t, clientEngine.ApplySync(ctx, resp, serverNode))

	// Second sync should be a no-op.
	req2, err := clientEngine.BuildSyncRequest(ctx, clientNode, "TEST", serverNode)
	require.NoError(t, err)
	assert.Len(t, req2.Events, 0, "second sync should push nothing")
}

func TestSync_TwoClients(t *testing.T) {
	ctx := context.Background()
	serverDB := setupDB(t, "server")
	clientADB := setupDB(t, "clientA")
	clientBDB := setupDB(t, "clientB")

	serverEngine := dsync.NewEngine(serverDB)
	clientAEngine := dsync.NewEngine(clientADB)
	clientBEngine := dsync.NewEngine(clientBDB)

	nodeA := domain.NodeID("client-A")
	nodeB := domain.NodeID("client-B")
	serverNode := domain.NodeID("server")
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)

	// Client A creates a work item.
	wiID := domain.WorkItemID("wrk_test_002")
	evt1 := createWorkItemEvent(wiID, "Server error", "actor_alice", t0)
	require.NoError(t, clientADB.AppendEvents(ctx, []domain.Event{evt1}))
	materialize(t, clientADB, wiID)

	// A syncs -> server.
	reqA, err := clientAEngine.BuildSyncRequest(ctx, nodeA, "TEST", serverNode)
	require.NoError(t, err)
	respA, err := serverEngine.HandleSync(ctx, *reqA)
	require.NoError(t, err)
	require.NoError(t, clientAEngine.ApplySync(ctx, respA, serverNode))

	// B syncs <- server (gets A's work item).
	reqB, err := clientBEngine.BuildSyncRequest(ctx, nodeB, "TEST", serverNode)
	require.NoError(t, err)
	assert.Len(t, reqB.Events, 0)
	respB, err := serverEngine.HandleSync(ctx, *reqB)
	require.NoError(t, err)
	assert.Len(t, respB.Events, 1)
	require.NoError(t, clientBEngine.ApplySync(ctx, respB, serverNode))

	// B should now have the work item.
	wiB, err := clientBDB.GetWorkItem(ctx, wiID)
	require.NoError(t, err)
	require.NotNil(t, wiB)
	assert.Equal(t, "Server error", wiB.Title)

	// B comments on the work item.
	headsB, err := clientBDB.GetHeads(ctx, wiID)
	require.NoError(t, err)
	evt2 := commentEvent(wiID, headsB, "I can reproduce this", "actor_bob", t0.Add(5*time.Minute))
	require.NoError(t, clientBDB.AppendEvents(ctx, []domain.Event{evt2}))
	materialize(t, clientBDB, wiID)

	// B syncs -> server.
	reqB2, err := clientBEngine.BuildSyncRequest(ctx, nodeB, "TEST", serverNode)
	require.NoError(t, err)
	assert.Len(t, reqB2.Events, 1)
	respB2, err := serverEngine.HandleSync(ctx, *reqB2)
	require.NoError(t, err)
	require.NoError(t, clientBEngine.ApplySync(ctx, respB2, serverNode))

	// A syncs <- server (gets B's comment).
	reqA2, err := clientAEngine.BuildSyncRequest(ctx, nodeA, "TEST", serverNode)
	require.NoError(t, err)
	respA2, err := serverEngine.HandleSync(ctx, *reqA2)
	require.NoError(t, err)
	assert.Len(t, respA2.Events, 1)
	require.NoError(t, clientAEngine.ApplySync(ctx, respA2, serverNode))

	// A should now have B's comment.
	wiA, err := clientADB.GetWorkItem(ctx, wiID)
	require.NoError(t, err)
	require.NotNil(t, wiA)
	assert.Len(t, wiA.Comments, 1)
	assert.Equal(t, "I can reproduce this", wiA.Comments[0].Body)
}

func TestSync_ConcurrentEditsConverge(t *testing.T) {
	ctx := context.Background()
	serverDB := setupDB(t, "server")
	clientADB := setupDB(t, "clientA")
	clientBDB := setupDB(t, "clientB")

	serverEngine := dsync.NewEngine(serverDB)
	clientAEngine := dsync.NewEngine(clientADB)
	clientBEngine := dsync.NewEngine(clientBDB)

	nodeA := domain.NodeID("client-A")
	nodeB := domain.NodeID("client-B")
	serverNode := domain.NodeID("server")
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)

	// Both clients start with the same work item (via server).
	wiID := domain.WorkItemID("wrk_test_003")
	evt1 := createWorkItemEvent(wiID, "Original title", "actor_alice", t0)

	// A creates and syncs.
	require.NoError(t, clientADB.AppendEvents(ctx, []domain.Event{evt1}))
	materialize(t, clientADB, wiID)

	reqA, _ := clientAEngine.BuildSyncRequest(ctx, nodeA, "TEST", serverNode)
	respA, _ := serverEngine.HandleSync(ctx, *reqA)
	clientAEngine.ApplySync(ctx, respA, serverNode)

	// B syncs to get the work item.
	reqB, _ := clientBEngine.BuildSyncRequest(ctx, nodeB, "TEST", serverNode)
	respB, _ := serverEngine.HandleSync(ctx, *reqB)
	clientBEngine.ApplySync(ctx, respB, serverNode)

	// Both now have the work item. Make concurrent edits.
	headsA, _ := clientADB.GetHeads(ctx, wiID)
	headsB, _ := clientBDB.GetHeads(ctx, wiID)

	// A changes title.
	evtA := titleEvent(wiID, headsA, "Title from A", "actor_alice", t0.Add(1*time.Minute))
	require.NoError(t, clientADB.AppendEvents(ctx, []domain.Event{evtA}))
	materialize(t, clientADB, wiID)

	// B changes title (slightly later).
	evtB := titleEvent(wiID, headsB, "Title from B", "actor_bob", t0.Add(2*time.Minute))
	require.NoError(t, clientBDB.AppendEvents(ctx, []domain.Event{evtB}))
	materialize(t, clientBDB, wiID)

	// A syncs first.
	reqA2, _ := clientAEngine.BuildSyncRequest(ctx, nodeA, "TEST", serverNode)
	respA2, _ := serverEngine.HandleSync(ctx, *reqA2)
	clientAEngine.ApplySync(ctx, respA2, serverNode)

	// B syncs (pushes B's edit, pulls A's edit).
	reqB2, _ := clientBEngine.BuildSyncRequest(ctx, nodeB, "TEST", serverNode)
	respB2, _ := serverEngine.HandleSync(ctx, *reqB2)
	clientBEngine.ApplySync(ctx, respB2, serverNode)

	// A syncs again to get B's edit.
	reqA3, _ := clientAEngine.BuildSyncRequest(ctx, nodeA, "TEST", serverNode)
	respA3, _ := serverEngine.HandleSync(ctx, *reqA3)
	clientAEngine.ApplySync(ctx, respA3, serverNode)

	// All three should converge to the same title.
	wiServer, _ := serverDB.GetWorkItem(ctx, wiID)
	wiA, _ := clientADB.GetWorkItem(ctx, wiID)
	wiAB, _ := clientBDB.GetWorkItem(ctx, wiID)

	require.NotNil(t, wiServer)
	require.NotNil(t, wiA)
	require.NotNil(t, wiAB)
	assert.Equal(t, wiServer.Title, wiA.Title, "server and A should converge")
	assert.Equal(t, wiServer.Title, wiAB.Title, "server and B should converge")
	assert.Equal(t, "Title from B", wiServer.Title, "later timestamp wins in causal order")
}

func TestSync_MetaPropagation(t *testing.T) {
	ctx := context.Background()
	server := setupDB(t, "server")
	engine := dsync.NewEngine(server)
	admin, other := newIdentity(t), newIdentity(t)
	engine.SetAdmins([]domain.ActorID{admin.ActorID})

	// change adds a label on a client and syncs. It returns why it was refused.
	change := func(db *sqlite.Store, by *crypto.Identity, label string, edit func(*dsync.SyncRequest)) string {
		t.Helper()
		if label != "" {
			meta, err := db.GetCurrentMeta(ctx)
			require.NoError(t, err)
			require.NoError(t, meta.AddLabel(domain.Label{Slug: label, Name: label}))
			require.NoError(t, db.SaveMeta(ctx, meta))
		}
		req, err := dsync.NewEngine(db).BuildSyncRequest(ctx, "c", "TEST", "server")
		require.NoError(t, err)
		require.NoError(t, req.SignMeta(by))
		if edit != nil {
			edit(req)
		}
		resp, err := engine.HandleSync(ctx, *req)
		require.NoError(t, err)
		require.NoError(t, dsync.NewEngine(db).ApplySync(ctx, resp, "server"))
		return resp.MetaRefused
	}
	has := func(db *sqlite.Store, label string) bool {
		meta, err := db.GetCurrentMeta(ctx)
		require.NoError(t, err)
		return meta.HasLabel(label)
	}

	a, b := setupDB(t, "a"), setupDB(t, "b")
	assert.Empty(t, change(a, admin, "", nil))
	assert.Contains(t, change(b, other, "mine", nil), "--admin "+string(other.ActorID))
	assert.Contains(t, change(a, admin, "urgent", func(r *dsync.SyncRequest) { r.SignedMeta = nil }), "not signed")
	assert.Contains(t, change(a, admin, "", func(r *dsync.SyncRequest) { r.SignedMeta.Data[20] ^= 1 }), "invalid signature")
	assert.Contains(t, change(a, admin, "", func(r *dsync.SyncRequest) {
		meta := *r.Meta
		meta.ProjectKey = "HIJACKED"
		r.Meta = &meta
		require.NoError(t, r.SignMeta(admin))
	}), "HIJACKED")
	assert.False(t, has(server, "mine") || has(server, "urgent"), "refused settings were stored")

	assert.Empty(t, change(a, admin, "", nil))
	assert.True(t, has(server, "urgent"))

	// b made another change at the same version: the server's stands.
	assert.Empty(t, change(b, other, "", nil))
	assert.True(t, has(b, "urgent"))
	assert.False(t, has(b, "mine"))

	_, err := engine.HandleSync(ctx, dsync.SyncRequest{NodeID: "c", ProjectKey: "OTHER"})
	require.ErrorIs(t, err, dsync.ErrWrongProject)
}

func TestSync_SharedIDPropagation(t *testing.T) {
	ctx := context.Background()
	serverDB := setupDB(t, "server")
	clientADB := setupDB(t, "clientA")
	clientBDB := setupDB(t, "clientB")

	serverEngine := dsync.NewEngine(serverDB)
	clientAEngine := dsync.NewEngine(clientADB)
	clientBEngine := dsync.NewEngine(clientBDB)

	nodeA := domain.NodeID("client-A")
	nodeB := domain.NodeID("client-B")
	serverNode := domain.NodeID("server")
	t0 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)

	// A creates and syncs (server assigns shared ID).
	wiID := domain.WorkItemID("wrk_test_shared")
	evt := createWorkItemEvent(wiID, "Test shared", "actor_alice", t0)
	require.NoError(t, clientADB.AppendEvents(ctx, []domain.Event{evt}))
	materialize(t, clientADB, wiID)

	reqA, _ := clientAEngine.BuildSyncRequest(ctx, nodeA, "TEST", serverNode)
	respA, _ := serverEngine.HandleSync(ctx, *reqA)
	require.NoError(t, clientAEngine.ApplySync(ctx, respA, serverNode))

	// Server should have assigned a shared ID.
	assert.NotEmpty(t, respA.SharedIDs)

	// B syncs and should receive the shared ID for the pulled work item.
	reqB, _ := clientBEngine.BuildSyncRequest(ctx, nodeB, "TEST", serverNode)
	respB, err := serverEngine.HandleSync(ctx, *reqB)
	require.NoError(t, err)
	require.NoError(t, clientBEngine.ApplySync(ctx, respB, serverNode))

	// B should have the shared ID.
	wiB, _ := clientBDB.GetWorkItem(ctx, wiID)
	require.NotNil(t, wiB)
	assert.NotEmpty(t, wiB.SharedID)
}

func TestSync_EmptySync(t *testing.T) {
	ctx := context.Background()
	serverDB := setupDB(t, "server")
	clientDB := setupDB(t, "client")

	serverEngine := dsync.NewEngine(serverDB)
	clientEngine := dsync.NewEngine(clientDB)

	clientNode := domain.NodeID("client-1")
	serverNode := domain.NodeID("server")

	// Empty sync — no events on either side.
	req, err := clientEngine.BuildSyncRequest(ctx, clientNode, "TEST", serverNode)
	require.NoError(t, err)
	assert.Len(t, req.Events, 0)

	resp, err := serverEngine.HandleSync(ctx, *req)
	require.NoError(t, err)
	assert.Len(t, resp.Events, 0)

	require.NoError(t, clientEngine.ApplySync(ctx, resp, serverNode))
}

func TestSync_IdempotentRequest(t *testing.T) {
	ctx := context.Background()
	serverDB := setupDB(t, "server")
	clientDB := setupDB(t, "client")

	serverEngine := dsync.NewEngine(serverDB)
	clientEngine := dsync.NewEngine(clientDB)

	clientNode := domain.NodeID("client-1")
	serverNode := domain.NodeID("server")
	t0 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)

	wiID := domain.WorkItemID("wrk_idem")
	evt := createWorkItemEvent(wiID, "Idempotent", "actor_alice", t0)
	require.NoError(t, clientDB.AppendEvents(ctx, []domain.Event{evt}))
	materialize(t, clientDB, wiID)

	req, _ := clientEngine.BuildSyncRequest(ctx, clientNode, "TEST", serverNode)

	// Send same request twice.
	resp1, err := serverEngine.HandleSync(ctx, *req)
	require.NoError(t, err)

	resp2, err := serverEngine.HandleSync(ctx, *req)
	require.NoError(t, err)

	// Both should succeed. Second should return no new events.
	assert.Len(t, resp1.Events, 0)
	assert.Len(t, resp2.Events, 0)

	// Server should have exactly one work item.
	wi, _ := serverDB.GetWorkItem(ctx, wiID)
	require.NotNil(t, wi)
	assert.Equal(t, "Idempotent", wi.Title)
}

func TestSync_ActorRegistration(t *testing.T) {
	ctx := context.Background()
	serverDB := setupDB(t, "server")

	serverEngine := dsync.NewEngine(serverDB)

	req := dsync.SyncRequest{
		NodeID:      "node_test",
		ProjectKey:  "TEST",
		Heads:       nil,
		Events:      nil,
		MetaVersion: 1,
		ActorID:     "actor_test",
		PublicKey:   "deadbeef1234",
	}

	_, err := serverEngine.HandleSync(ctx, req)
	require.NoError(t, err)

	// Actor should be registered.
	key, err := serverDB.GetActorPublicKey(ctx, "actor_test")
	require.NoError(t, err)
	assert.Equal(t, "deadbeef1234", key)
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

// syncClient is a client DB plus helpers that mimic the CLI's create and sync.
type syncClient struct {
	t    *testing.T
	db   *sqlite.Store
	node domain.NodeID
}

func (c syncClient) create(id domain.WorkItemID, at time.Time) domain.SharedID {
	c.t.Helper()
	ctx := context.Background()
	require.NoError(c.t, c.db.AppendEvents(ctx, []domain.Event{createWorkItemEvent(id, string(id), "actor_x", at)}))
	materialize(c.t, c.db, id)
	sid, err := c.db.AllocateSharedID(ctx, id, "TEST")
	require.NoError(c.t, err)
	return sid
}

func (c syncClient) request(server *sqlite.Store) *dsync.SyncResponse {
	c.t.Helper()
	ctx := context.Background()
	req, err := dsync.NewEngine(c.db).BuildSyncRequest(ctx, c.node, "TEST", "server")
	require.NoError(c.t, err)
	resp, err := dsync.NewEngine(server).HandleSync(ctx, *req)
	require.NoError(c.t, err)
	return resp
}

func (c syncClient) sync(server *sqlite.Store) []store.SharedIDChange {
	c.t.Helper()
	applied, err := dsync.NewEngine(c.db).ApplySyncWithChanges(context.Background(), c.request(server), "server")
	require.NoError(c.t, err)
	return applied.SharedIDs
}

func sharedIDs(t *testing.T, db *sqlite.Store) map[domain.WorkItemID]domain.SharedID {
	t.Helper()
	ids, err := db.GetSharedIDs(context.Background())
	require.NoError(t, err)
	return ids
}

func TestSync_OfflineSharedIDCollision(t *testing.T) {
	server := setupDB(t, "server")
	a := syncClient{t, setupDB(t, "a"), "a"}
	b := syncClient{t, setupDB(t, "b"), "b"}
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)

	a.create("wrk_a1", t0)
	a.create("wrk_a2", t0.Add(time.Minute))
	b.create("wrk_b1", t0)
	b.create("wrk_b2", t0.Add(time.Minute))

	assert.Empty(t, a.sync(server), "first client keeps its numbers")
	changes := b.sync(server)
	assert.Contains(t, changes, store.SharedIDChange{WorkItemID: "wrk_b1", Title: "wrk_b1", Old: "TEST-1", New: "TEST-3"})
	assert.Contains(t, changes, store.SharedIDChange{WorkItemID: "wrk_b2", Title: "wrk_b2", Old: "TEST-2", New: "TEST-4"})
	a.sync(server)

	want := map[domain.WorkItemID]domain.SharedID{
		"wrk_a1": "TEST-1", "wrk_a2": "TEST-2", "wrk_b1": "TEST-3", "wrk_b2": "TEST-4",
	}
	assert.Equal(t, want, sharedIDs(t, server))
	assert.Equal(t, want, sharedIDs(t, a.db))
	assert.Equal(t, want, sharedIDs(t, b.db))

	// New items are numbered after pulled ones, and re-syncing changes nothing.
	assert.Equal(t, domain.SharedID("TEST-5"), a.create("wrk_a3", t0.Add(time.Hour)))
	assert.Empty(t, a.sync(server))
	assert.Empty(t, a.sync(server))
}

// The server numbers items in creation order regardless of the order events
// arrive in, so connecting an existing project to a new server is harmless.
func TestSync_FirstSyncKeepsNumbering(t *testing.T) {
	server := setupDB(t, "server")
	a := syncClient{t, setupDB(t, "a"), "a"}
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 15; i++ {
		// IDs sort opposite to creation order.
		a.create(domain.WorkItemID(fmt.Sprintf("wrk_%02d", 50-i)), t0.Add(time.Duration(i)*time.Minute))
	}
	before := sharedIDs(t, a.db)
	assert.Empty(t, a.sync(server))
	assert.Equal(t, before, sharedIDs(t, server))
}

// A client left half-synced by the old collision failure has the events but
// not the shared IDs. The next sync must repair it.
func TestSync_RecoversFromInterruptedApply(t *testing.T) {
	ctx := context.Background()
	server := setupDB(t, "server")
	a := syncClient{t, setupDB(t, "a"), "a"}
	b := syncClient{t, setupDB(t, "b"), "b"}
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	a.create("wrk_a1", t0)
	b.create("wrk_b1", t0)
	a.sync(server)

	resp := b.request(server)
	require.NoError(t, b.db.AppendEvents(ctx, resp.Events))
	materialize(t, b.db, "wrk_a1") // interrupted here

	b.sync(server)
	assert.Equal(t, sharedIDs(t, server), sharedIDs(t, b.db))
}

// An item created while a sync is in flight is unknown to the server. If its
// provisional ID was just given to another item, it moves to a free number.
func TestSync_ItemCreatedDuringSync(t *testing.T) {
	ctx := context.Background()
	server := setupDB(t, "server")
	a := syncClient{t, setupDB(t, "a"), "a"}
	b := syncClient{t, setupDB(t, "b"), "b"}
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	a.create("wrk_a1", t0)
	a.sync(server)

	resp := b.request(server)
	assert.Equal(t, domain.SharedID("TEST-1"), b.create("wrk_b1", t0))
	require.NoError(t, dsync.NewEngine(b.db).ApplySync(ctx, resp, "server"))
	assert.Equal(t, map[domain.WorkItemID]domain.SharedID{"wrk_a1": "TEST-1", "wrk_b1": "TEST-2"}, sharedIDs(t, b.db))

	b.sync(server)
	assert.Equal(t, sharedIDs(t, server), sharedIDs(t, b.db))
}

// chain adds n comments to an item, each following the one before.
func (c syncClient) chain(id domain.WorkItemID, n int) {
	ctx := context.Background()
	for range n {
		heads, err := c.db.GetHeads(ctx, id)
		require.NoError(c.t, err)
		require.NoError(c.t, c.db.AppendEvents(ctx, []domain.Event{commentEvent(id, heads, "x", "actor_a", time.Now())}))
	}
}

func TestSync_SendsOnlyWhatIsMissing(t *testing.T) {
	ctx := context.Background()
	server := setupDB(t, "server")
	a := syncClient{t, setupDB(t, "a"), "a"}
	b := syncClient{t, setupDB(t, "b"), "b"}
	heads := func(want int) {
		t.Helper()
		for _, db := range []*sqlite.Store{server, a.db} {
			got, err := db.GetHeads(ctx, "wrk_1")
			require.NoError(t, err)
			assert.Len(t, got, want)
		}
	}
	exchange := func(c syncClient) (pushed, pulled int) {
		t.Helper()
		req, err := dsync.NewEngine(c.db).BuildSyncRequest(ctx, c.node, "TEST", "server")
		require.NoError(t, err)
		resp, err := dsync.NewEngine(server).HandleSync(ctx, *req)
		require.NoError(t, err)
		require.NoError(t, dsync.NewEngine(c.db).ApplySync(ctx, resp, "server"))
		return len(req.Events), len(resp.Events)
	}
	is := func(c syncClient, wantPushed, wantPulled int) {
		t.Helper()
		pushed, pulled := exchange(c)
		assert.Equal(t, []int{wantPushed, wantPulled}, []int{pushed, pulled}, "pushed and pulled")
	}

	a.create("wrk_1", time.Now())
	a.chain("wrk_1", 5)
	is(a, 6, 0)
	heads(1)
	is(a, 0, 0)
	is(b, 0, 6)

	// Both go on from the same point.
	a.chain("wrk_1", 1)
	b.chain("wrk_1", 1)
	is(a, 1, 0)
	is(b, 1, 1)
	is(a, 0, 1)
	heads(2)
	a.chain("wrk_1", 1)
	is(a, 1, 0)
	heads(1)
}
