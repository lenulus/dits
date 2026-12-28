package sync_test

import (
	"context"
	"testing"
	"time"

	"github.com/lenulus/dits/internal/crypto"
	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/store/sqlite"
	dsync "github.com/lenulus/dits/internal/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newIdentity(t *testing.T) *crypto.Identity {
	t.Helper()
	id, err := crypto.GenerateIdentity()
	require.NoError(t, err)
	return id
}

// signedEvent claims to be from actor but is signed with signer's key.
func signedEvent(t *testing.T, actor domain.ActorID, signer *crypto.Identity) domain.Event {
	t.Helper()
	e := createWorkItemEvent(domain.NewWorkItemID(), "x", actor, time.Now().UTC())
	key, err := signer.PrivKey()
	require.NoError(t, err)
	require.NoError(t, crypto.SignEvent(&e, "TEST", key))
	return e
}

func push(actor domain.ActorID, publicKey string, events ...domain.Event) dsync.SyncRequest {
	return dsync.SyncRequest{NodeID: "node", ProjectKey: "TEST", ActorID: actor, PublicKey: publicKey, Events: events}
}

func TestSignatures(t *testing.T) {
	ctx := context.Background()
	alice, mallory := newIdentity(t), newIdentity(t)
	unsigned := createWorkItemEvent(domain.NewWorkItemID(), "x", alice.ActorID, time.Now().UTC())

	cases := []struct {
		name    string
		before  []dsync.SyncRequest // sent in warn mode
		req     dsync.SyncRequest
		wantErr string // in reject mode; warn mode accepts everything
	}{
		{"valid", nil, push(alice.ActorID, alice.PublicKey, signedEvent(t, alice.ActorID, alice)), ""},
		{"unsigned", nil, push(alice.ActorID, alice.PublicKey, unsigned), "no signature"},
		{"unknown actor", nil, push(mallory.ActorID, mallory.PublicKey, signedEvent(t, alice.ActorID, alice)), "no public key registered"},
		{"no key presented", nil, push(alice.ActorID, "", signedEvent(t, alice.ActorID, alice)), "no public key registered"},
		{"forged", []dsync.SyncRequest{push(alice.ActorID, alice.PublicKey)},
			push(mallory.ActorID, mallory.PublicKey, signedEvent(t, alice.ActorID, mallory)), "invalid signature"},
		{"key replaced", []dsync.SyncRequest{push(alice.ActorID, alice.PublicKey)},
			push(alice.ActorID, mallory.PublicKey, signedEvent(t, alice.ActorID, mallory)), "different public key"},
		{"key of another actor", nil,
			push(alice.ActorID, mallory.PublicKey, signedEvent(t, alice.ActorID, mallory)), "does not belong"},
		{"actor ID squatted", []dsync.SyncRequest{push(alice.ActorID, mallory.PublicKey)},
			push(alice.ActorID, alice.PublicKey, signedEvent(t, alice.ActorID, alice)), ""},
		{"malformed registered key", []dsync.SyncRequest{push(alice.ActorID, "abcd")},
			push("", "", signedEvent(t, alice.ActorID, alice)), "invalid public key"},
	}
	for _, tc := range cases {
		for _, mode := range []string{dsync.SignatureModeWarn, dsync.SignatureModeReject} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				db := setupDB(t, "server")
				engine := dsync.NewEngine(db)
				for _, r := range tc.before {
					_, err := engine.HandleSync(ctx, r)
					require.NoError(t, err)
				}
				engine.SetSignatureMode(mode)
				_, err := engine.HandleSync(ctx, tc.req)

				wi, getErr := db.GetWorkItem(ctx, tc.req.Events[0].WorkItemID)
				require.NoError(t, getErr)
				if mode == dsync.SignatureModeReject && tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					assert.Nil(t, wi, "a rejected event was stored")
					return
				}
				require.NoError(t, err)
				assert.NotNil(t, wi)
			})
		}
	}
}

func TestRegisteredKeyIsNotReplaced(t *testing.T) {
	ctx := context.Background()
	db := setupDB(t, "server")
	alice, mallory := newIdentity(t), newIdentity(t)
	engine := dsync.NewEngine(db) // warn mode
	for _, key := range []string{alice.PublicKey, mallory.PublicKey} {
		_, err := engine.HandleSync(ctx, push(alice.ActorID, key))
		require.NoError(t, err)
	}
	key, err := db.GetActorPublicKey(ctx, alice.ActorID)
	require.NoError(t, err)
	assert.Equal(t, alice.PublicKey, key)
}

func TestSync_Names(t *testing.T) {
	ctx := context.Background()
	alice, bob, mallory := newIdentity(t), newIdentity(t), newIdentity(t)
	name := func(id *crypto.Identity, name string, at time.Time) domain.ActorName {
		n, err := id.SignName(name, at)
		require.NoError(t, err)
		return n
	}
	now := time.Now()
	server := setupDB(t, "server")
	engine := dsync.NewEngine(server)
	aliceDB, bobDB := setupDB(t, "alice"), setupDB(t, "bob")
	require.NoError(t, aliceDB.SaveActorName(ctx, name(alice, "alice", now)))
	require.NoError(t, bobDB.SaveActorName(ctx, name(bob, "bob", now)))

	exchange := func(db *sqlite.Store) map[domain.ActorID]string {
		client := dsync.NewEngine(db)
		req, err := client.BuildSyncRequest(ctx, "node", "TEST", "server")
		require.NoError(t, err)
		resp, err := engine.HandleSync(ctx, *req)
		require.NoError(t, err)
		require.NoError(t, client.ApplySync(ctx, resp, "server"))
		names, err := db.GetActorNames(ctx)
		require.NoError(t, err)
		out := map[domain.ActorID]string{}
		for _, n := range names {
			out[n.ActorID] = n.Name
		}
		return out
	}
	// Named at the same time on two machines: neither is lost.
	exchange(aliceDB)
	both := map[domain.ActorID]string{alice.ActorID: "alice", bob.ActorID: "bob"}
	assert.Equal(t, both, exchange(bobDB))
	assert.Equal(t, both, exchange(aliceDB))

	// Nobody can rename someone else, whatever the signature mode.
	forged := name(mallory, "boss", now.Add(time.Hour))
	forged.ActorID = alice.ActorID
	for _, mode := range []string{dsync.SignatureModeIgnore, dsync.SignatureModeWarn, dsync.SignatureModeReject} {
		engine.SetSignatureMode(mode)
		_, err := engine.HandleSync(ctx, dsync.SyncRequest{NodeID: "m", ProjectKey: "TEST", Names: []domain.ActorName{forged}})
		require.NoError(t, err)
	}
	assert.Equal(t, both, exchange(aliceDB))

	// A later name replaces an earlier one, which cannot come back.
	require.NoError(t, aliceDB.SaveActorName(ctx, name(alice, "ally", now.Add(time.Second))))
	both[alice.ActorID] = "ally"
	exchange(aliceDB)
	assert.Equal(t, both, exchange(bobDB))
	require.NoError(t, bobDB.SaveActorName(ctx, name(alice, "alice", now)))
	assert.Equal(t, both, exchange(bobDB))

	// A client must not trust the server either.
	require.NoError(t, dsync.NewEngine(bobDB).ApplySync(ctx, &dsync.SyncResponse{Names: []domain.ActorName{forged}}, "server"))
	assert.Equal(t, both, exchange(bobDB))
}

// A machine presents one key when it syncs, but may hold several agents' work.
func TestSync_NamesRegisterKeys(t *testing.T) {
	ctx := context.Background()
	owner, agent := newIdentity(t), newIdentity(t)
	name, err := agent.SignName("w1", time.Now())
	require.NoError(t, err)
	engine := dsync.NewEngine(setupDB(t, "server"))
	engine.SetSignatureMode(dsync.SignatureModeReject)

	req := push(owner.ActorID, owner.PublicKey, signedEvent(t, agent.ActorID, agent))
	_, err = engine.HandleSync(ctx, req)
	require.ErrorContains(t, err, "no public key registered")
	req.Names = []domain.ActorName{name}
	_, err = engine.HandleSync(ctx, req)
	require.NoError(t, err)
}

func TestEventsOfAnotherProjectAreRefused(t *testing.T) {
	alice := newIdentity(t)
	e := createWorkItemEvent(domain.NewWorkItemID(), "x", alice.ActorID, time.Now().UTC())
	key, err := alice.PrivKey()
	require.NoError(t, err)
	require.NoError(t, crypto.SignEvent(&e, "OTHER", key))
	engine := dsync.NewEngine(setupDB(t, "server"))
	engine.SetSignatureMode(dsync.SignatureModeReject)
	_, err = engine.HandleSync(context.Background(), push(alice.ActorID, alice.PublicKey, e))
	require.ErrorIs(t, err, dsync.ErrForged)
}
