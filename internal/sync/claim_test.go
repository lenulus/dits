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

func TestHandleClaim(t *testing.T) {
	ctx := context.Background()
	alice, bob := newIdentity(t), newIdentity(t)
	db := setupDB(t, "server")
	engine := dsync.NewEngine(db)
	engine.SetSignatureMode(dsync.SignatureModeReject)
	item := signedEvent(t, alice.ActorID, alice)
	_, err := engine.HandleSync(ctx, push(alice.ActorID, alice.PublicKey, item))
	require.NoError(t, err)

	event := func(by *crypto.Identity, etype domain.EventType, payload any, parents ...domain.EventID) domain.Event {
		e := domain.Event{ID: domain.NewEventID(), WorkItemID: item.WorkItemID, Type: etype, ParentEventIDs: parents,
			ActorID: by.ActorID, Timestamp: time.Now().UTC(), Payload: domain.MustMarshalPayload(payload)}
		key, err := by.PrivKey()
		require.NoError(t, err)
		require.NoError(t, crypto.SignEvent(&e, "TEST", key))
		return e
	}
	lease := func(by *crypto.Identity, parents ...domain.EventID) domain.Event {
		return event(by, domain.EventWorkLeased, domain.LeasedPayload{LeaseID: domain.NewLeaseID(), LeaseDurationSec: 60, LeaseExpiresAt: time.Now().Add(time.Minute), Generation: 1}, parents...)
	}
	claim := func(by *crypto.Identity, events ...domain.Event) error {
		return engine.HandleClaim(ctx, dsync.ClaimRequest{ProjectKey: "TEST", ActorID: by.ActorID, PublicKey: by.PublicKey, Events: events})
	}
	forged := lease(alice, item.ID)
	forged.ActorID = bob.ActorID

	require.ErrorIs(t, claim(bob, lease(bob)), dsync.ErrClaimStale)
	require.ErrorIs(t, claim(bob, lease(bob, "evt_other")), dsync.ErrClaimStale)
	require.ErrorContains(t, claim(bob, forged), "invalid signature")
	require.Error(t, claim(bob))
	require.ErrorIs(t, engine.HandleClaim(ctx, dsync.ClaimRequest{ProjectKey: "OTHER", Events: []domain.Event{lease(bob, item.ID)}}), dsync.ErrWrongProject)
	require.Error(t, claim(bob, event(bob, domain.EventWorkClosed, domain.ClosedPayload{}, item.ID)), "a claim must not smuggle in other changes")
	require.Error(t, claim(bob, lease(bob, item.ID), lease(bob, item.ID)), "events must follow each other")
	wi, err := db.GetWorkItem(ctx, item.WorkItemID)
	require.NoError(t, err)
	assert.Nil(t, wi.LeaseHolder, "a refused claim left something behind")

	granted := lease(alice, item.ID)
	require.NoError(t, claim(alice, granted))
	require.ErrorIs(t, claim(bob, lease(bob, item.ID)), dsync.ErrClaimStale)
	require.ErrorContains(t, claim(bob, lease(bob, granted.ID)), "already leased")
	require.ErrorContains(t, claim(bob, lease(bob, item.ID, granted.ID)), "already leased", "older clients name superseded events too")
	require.ErrorIs(t, claim(bob, lease(bob, granted.ID, "evt_other")), dsync.ErrClaimStale)
}
