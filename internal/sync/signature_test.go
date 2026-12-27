package sync_test

import (
	"context"
	"testing"
	"time"

	"github.com/lenulus/pf/internal/crypto"
	"github.com/lenulus/pf/internal/domain"
	dsync "github.com/lenulus/pf/internal/sync"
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
	require.NoError(t, crypto.SignEvent(&e, key))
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
