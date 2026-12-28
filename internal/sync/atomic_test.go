package sync_test

import (
	"context"
	"testing"
	"time"

	"github.com/lenulus/dits/internal/crypto"
	"github.com/lenulus/dits/internal/domain"
	dsync "github.com/lenulus/dits/internal/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func signedBy(t *testing.T, id *crypto.Identity, e domain.Event) domain.Event {
	t.Helper()
	e.ActorID = id.ActorID
	key, err := id.PrivKey()
	require.NoError(t, err)
	require.NoError(t, crypto.SignEvent(&e, "TEST", key))
	return e
}

func created(id string) domain.Event {
	return domain.Event{ID: domain.EventID("evt_" + id), WorkItemID: domain.WorkItemID("wrk_" + id), Type: domain.EventWorkCreated,
		ActorID: "actor_x", Timestamp: time.Now().UTC(), Payload: domain.MustMarshalPayload(domain.WorkCreatedPayload{Title: id, Kind: "task"})}
}

func TestAFailedSyncStoresNothing(t *testing.T) {
	ctx := context.Background()
	broken := created("2")
	broken.Payload = []byte(`{"title": 7}`)
	alice := newIdentity(t)
	name, err := alice.SignName("alice", time.Now())
	require.NoError(t, err)

	server := setupDB(t, "server")
	req := dsync.SyncRequest{NodeID: "c", ProjectKey: "TEST", ActorID: alice.ActorID, PublicKey: alice.PublicKey,
		Names: []domain.ActorName{name}, Events: []domain.Event{created("1"), broken}}
	_, err = dsync.NewEngine(server).HandleSync(ctx, req)
	require.Error(t, err)

	client := setupDB(t, "client")
	_, err = dsync.NewEngine(client).ApplySyncWithChanges(ctx, &dsync.SyncResponse{Events: req.Events, Names: req.Names}, "server")
	require.Error(t, err)

	claimant := setupDB(t, "claimant")
	require.Error(t, dsync.NewEngine(claimant).HandleClaim(ctx, dsync.ClaimRequest{ProjectKey: "TEST", ActorID: alice.ActorID, PublicKey: alice.PublicKey,
		Names: req.Names, Events: []domain.Event{{WorkItemID: "wrk_1", Type: domain.EventWorkLeased}}}))

	for _, db := range []interface {
		GetActorPublicKey(context.Context, domain.ActorID) (string, error)
		GetActorNames(context.Context) ([]domain.ActorName, error)
		HasEvent(context.Context, domain.EventID) (bool, error)
	}{server, client, claimant} {
		has, err := db.HasEvent(ctx, "evt_1")
		require.NoError(t, err)
		assert.False(t, has, "kept an event")
		names, err := db.GetActorNames(ctx)
		require.NoError(t, err)
		assert.Empty(t, names)
		key, err := db.GetActorPublicKey(ctx, alice.ActorID)
		require.NoError(t, err)
		assert.Empty(t, key)
	}

	// The same without the broken event works.
	req.Events = req.Events[:1]
	_, err = dsync.NewEngine(server).HandleSync(ctx, req)
	require.NoError(t, err)
}

func TestClientsCheckWhatTheyPull(t *testing.T) {
	ctx := context.Background()
	alice, mallory := newIdentity(t), newIdentity(t)
	author := setupDB(t, "author")
	require.NoError(t, author.RegisterActor(ctx, alice.ActorID, alice.PublicKey, "a"))
	require.NoError(t, dsync.NewEngine(author).Ingest(ctx, []domain.Event{signedBy(t, alice, created("1"))}))

	// Alice has no name and did not sync herself: her key comes with her work.
	server := setupDB(t, "server")
	engine := dsync.NewEngine(server)
	engine.SetSignatureMode(dsync.SignatureModeReject)
	req, err := dsync.NewEngine(author).BuildSyncRequest(ctx, "a", "TEST", "server")
	require.NoError(t, err)
	_, err = engine.HandleSync(ctx, *req)
	require.NoError(t, err)

	reader := setupDB(t, "reader")
	pull := func() *dsync.SyncResponse {
		req, err := dsync.NewEngine(reader).BuildSyncRequest(ctx, "r", "TEST", "server")
		require.NoError(t, err)
		resp, err := engine.HandleSync(ctx, *req)
		require.NoError(t, err)
		return resp
	}
	resp := pull()
	require.Len(t, resp.Events, 1)
	applied, err := dsync.NewEngine(reader).ApplySyncWithChanges(ctx, resp, "server")
	require.NoError(t, err)
	assert.Zero(t, applied.Unverified)

	// Someone changes the server's database.
	forged := signedBy(t, mallory, created("2"))
	forged.ActorID = alice.ActorID
	unsigned := created("3")
	require.NoError(t, dsync.NewEngine(server).Ingest(ctx, []domain.Event{unsigned}))
	applied, err = dsync.NewEngine(reader).ApplySyncWithChanges(ctx, pull(), "server")
	require.NoError(t, err)
	assert.Equal(t, 1, applied.Unverified)

	require.NoError(t, dsync.NewEngine(server).Ingest(ctx, []domain.Event{forged}))
	resp = pull()
	_, err = dsync.NewEngine(reader).ApplySyncWithChanges(ctx, resp, "server")
	require.ErrorIs(t, err, dsync.ErrForged)
	has, err := reader.HasEvent(ctx, forged.ID)
	require.NoError(t, err)
	assert.False(t, has)

	lenient := dsync.NewEngine(reader)
	lenient.AcceptForged()
	_, err = lenient.ApplySyncWithChanges(ctx, resp, "server")
	require.NoError(t, err)
}

// A second copy of an event, with other parents, must not change the history.
func TestKnownEventsStayAsTheyAre(t *testing.T) {
	ctx := context.Background()
	server := setupDB(t, "server")
	engine := dsync.NewEngine(server)
	a, b := created("1"), created("1")
	b.ID, b.Type, b.Payload = "evt_1b", domain.EventWorkCommented, domain.MustMarshalPayload(domain.CommentPayload{Body: "x"})
	b.ParentEventIDs = []domain.EventID{a.ID}
	push := func(events ...domain.Event) {
		t.Helper()
		_, err := engine.HandleSync(ctx, dsync.SyncRequest{NodeID: "c", ProjectKey: "TEST", Events: events})
		require.NoError(t, err)
	}
	push(a, b)
	a.ParentEventIDs = []domain.EventID{b.ID}
	push(a)
	got, err := server.GetEvent(ctx, a.ID)
	require.NoError(t, err)
	assert.Empty(t, got.ParentEventIDs)
	heads, err := server.GetHeads(ctx, a.WorkItemID)
	require.NoError(t, err)
	assert.Equal(t, []domain.EventID{b.ID}, heads)
}

func TestEventsInACircleAreRefused(t *testing.T) {
	ctx := context.Background()
	server := setupDB(t, "server")
	a, b := created("1"), created("1")
	b.ID, b.Type, b.Payload = "evt_1b", domain.EventWorkCommented, domain.MustMarshalPayload(domain.CommentPayload{Body: "x"})
	a.ParentEventIDs, b.ParentEventIDs = []domain.EventID{b.ID}, []domain.EventID{a.ID}
	push := func(e domain.Event) error {
		_, err := dsync.NewEngine(server).HandleSync(ctx, dsync.SyncRequest{NodeID: "c", ProjectKey: "TEST", Events: []domain.Event{e}})
		return err
	}
	require.NoError(t, push(a)) // its parent may still come
	require.ErrorIs(t, push(b), domain.ErrCycle)
	has, err := server.HasEvent(ctx, b.ID)
	require.NoError(t, err)
	assert.False(t, has)
}
