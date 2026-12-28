package workops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lenulus/dits/internal/domain"
	dsync "github.com/lenulus/dits/internal/sync"
)

// How long a command waits for the server when it was not asked to sync.
const shareTimeout = 30 * time.Second

// How long a command that only shows things waits for the server to answer.
const refreshPatience = 5 * time.Second

type sharingKey struct{}

// shared runs f and, if the project has a server, syncs afterwards. It is for
// changes to who works on what: until others get those, they may take the work.
// The change stands even if the sync fails.
func shared[T any](w *WorkOps, ctx context.Context, f func(context.Context) (T, error)) (T, error) {
	if ctx.Value(sharingKey{}) != nil || w.Proj.Config.ServerURL == "" {
		return f(ctx)
	}
	res, err := f(context.WithValue(ctx, sharingKey{}, true))
	if err != nil {
		return res, err
	}
	syncCtx, cancel := context.WithTimeout(ctx, shareTimeout)
	defer cancel()
	err = w.syncQuietly(syncCtx, 0)
	w.Shared = err == nil
	if err != nil {
		w.notify("Done here, but others do not see it yet: %v. Run dits sync when the server can be reached.", err)
	}
	return res, nil
}

// syncQuietly syncs, and reports only what changes the meaning of an ID.
func (w *WorkOps) syncQuietly(ctx context.Context, patience time.Duration) error {
	res, err := w.sync(ctx, "", patience)
	if res != nil {
		for _, c := range res.Renumbered {
			w.notify("%s is now %s: %s", c.Old, c.New, c.Title)
		}
	}
	return err
}

// notify tells the user something that is not part of the result.
func (w *WorkOps) notify(format string, args ...any) {
	if w.OnNotice != nil {
		w.OnNotice(fmt.Sprintf(format, args...))
	}
}

// claim gets a lease from the server, so that nobody else can have it, and then
// records it here.
//
// It asks pick for the item each time it has synced, up to tries times: others
// may change the item between the sync and the claim.
func (w *WorkOps) claim(ctx context.Context, pick picker, tries int) (*LeaseResult, error) {
	ctx, cancel := context.WithTimeout(ctx, shareTimeout)
	defer cancel()
	unreachable := func(err error) error {
		return &unreachableError{fmt.Errorf("the server did not grant the lease: %w. To work without it, use --offline: someone else may then do the same work, or may have finished it already", err)}
	}
	token, err := w.Proj.RemoteToken(w.Proj.Config.ServerURL)
	if err != nil {
		return nil, err
	}
	client := dsync.NewClient(w.Proj.Config.ServerURL).WithToken(token)

	for range tries {
		if err := w.syncQuietly(ctx, 0); err != nil {
			return nil, unreachable(err)
		}
		var events []domain.Event
		// Under the lock, so that another agent here cannot lease the item
		// between looking at it and at its history.
		res, err := locked(w, ctx, func(ctx context.Context) (res *LeaseResult, err error) {
			id, err := pick(ctx)
			if err != nil {
				return nil, err
			}
			res, events, err = w.newLease(ctx, id)
			return res, err
		})
		if err != nil {
			return nil, err
		}
		for i := range events {
			if err := w.SignEvent(&events[i]); err != nil {
				return nil, err
			}
		}
		names, err := w.Proj.DB.GetActorNames(ctx)
		if err != nil {
			return nil, err
		}
		req := &dsync.ClaimRequest{ProjectKey: w.Proj.Config.ProjectKey, NodeID: w.Proj.Config.NodeID, Names: names, Events: events}
		if w.Proj.Identity != nil {
			req.ActorID, req.PublicKey = w.Proj.Identity.ActorID, w.Proj.Identity.PublicKey
		}
		switch err := client.Claim(ctx, req); {
		case errors.Is(err, dsync.ErrClaimStale):
			continue
		case errors.Is(err, dsync.ErrClaimUnsupported):
			w.notify("This server is too old to grant leases, so someone else may lease the same item at the same time.")
			return shared(w, ctx, func(ctx context.Context) (*LeaseResult, error) { return w.leaseHere(ctx, pick) })
		case errors.As(err, new(*dsync.StatusError)):
			return nil, fmt.Errorf("the server refused the lease: %w", err)
		case err != nil:
			return nil, unreachable(err)
		}
		res.WorkItem, err = locked(w, ctx, func(ctx context.Context) (*domain.WorkItem, error) {
			if err := dsync.NewEngine(w.Proj.DB).Ingest(ctx, events); err != nil {
				return nil, fmt.Errorf("the server granted the lease, but it could not be stored here (dits sync gets it): %w", err)
			}
			return w.Proj.DB.GetWorkItem(ctx, res.Before.ID)
		})
		return res, err
	}
	return nil, errors.New("others keep getting there first; try again")
}

// Refresh syncs, if the project has a server, so that what is shown next is
// what others see too. If that fails, it says how old the copy here is, and
// returns false.
func (w *WorkOps) Refresh(ctx context.Context) bool {
	if w.Proj.Config.ServerURL == "" {
		return true
	}
	syncCtx, cancel := context.WithTimeout(ctx, shareTimeout)
	defer cancel()
	err := w.syncQuietly(syncCtx, refreshPatience)
	if err == nil {
		return true
	}
	age := "this machine has never synced"
	if at, dbErr := w.Proj.DB.GetLastSync(ctx, defaultServerNodeID); dbErr == nil && !at.IsZero() {
		age = fmt.Sprintf("last synced %s ago, at %s", max(0, time.Since(at)).Round(time.Second), at.Format(time.RFC3339))
	}
	w.notify("This may be out of date (%s): %v", age, err)
	return false
}

// RefreshItem is Refresh, and then returns the item meant by ref. That is the
// one meant before, if the sync gives its short ID to another.
func (w *WorkOps) RefreshItem(ctx context.Context, ref string) (*domain.WorkItem, error) {
	if known, err := w.ResolveWorkItem(ctx, ref); err == nil {
		ref = string(known.ID)
	}
	w.Refresh(ctx)
	return w.ResolveWorkItem(ctx, ref)
}

// unreachableError means that the server could not be asked for a lease.
type unreachableError struct{ error }

func (e *unreachableError) Unwrap() error { return e.error }
