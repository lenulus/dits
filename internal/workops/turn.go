package workops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lenulus/dits/internal/domain"
)

// How long to ask the server whether a late agent may go on.
const turnPatience = 10 * time.Second

// lostTurnError means that someone else has taken over the actor's work.
type lostTurnError struct{ msg string }

func (e *lostTurnError) Error() string { return e.msg }

// keepTurn is for an actor who is about to record work on an item. If their
// lease has run out, someone else may be at it by now, which the copy here does
// not tell. So it takes the lease again, by way of the server if there is one:
// then nobody can come between this check and what follows. It fails if the work
// is no longer theirs. If the server cannot say, it warns, and the work goes on.
//
// It must be called without the lock, as it can take a while.
func (w *WorkOps) keepTurn(ctx context.Context, id domain.WorkItemID) (again bool, err error) {
	if ctx.Value(lockedKey{}) != nil {
		return false, nil
	}
	wi, err := w.getWorkItem(ctx, id)
	if err != nil {
		return false, err
	}
	remote := w.Proj.Config.ServerURL != ""
	if mine := wi.Interrupted(); mine == nil || mine.ActorID != w.ActorID() {
		// Either all is well, or checkTurn refuses it: with the latest news, unless
		// the lease is surely held. Clocks differ a little, so near its end it is not.
		held := wi.LeaseHolder != nil && *wi.LeaseHolder == w.ActorID() && (wi.LeaseExpiresAt == nil || time.Until(*wi.LeaseExpiresAt) > time.Minute)
		if remote && !held {
			// If this fails, so does the sync afterwards, which reports it.
			if err := w.syncQuietly(ctx, turnPatience); err != nil {
				w.Logger().DebugContext(ctx, "could not look whether the lease is still held", "error", err)
			}
		}
		return false, nil
	}

	pick := func(ctx context.Context) (domain.WorkItemID, error) {
		wi, err := w.getWorkItem(ctx, id)
		if err != nil {
			return "", err
		}
		return id, w.checkTurn(ctx, wi)
	}
	if remote {
		ctx, cancel := context.WithTimeout(ctx, turnPatience)
		defer cancel()
		_, err = w.claim(ctx, pick, 5)
	} else {
		_, err = w.leaseHere(ctx, pick)
	}
	if err == nil || errors.As(err, new(*lostTurnError)) {
		return err == nil, err
	}
	w.notify("Your lease on %s had run out, and it is not known whether someone else has taken the item since: %v. This was recorded all the same. Before you go on, sync and look at the item again.", DisplayID(wi), err)
	return false, nil
}

// checkTurn refuses to record work on an item that the actor no longer has.
func (w *WorkOps) checkTurn(ctx context.Context, wi *domain.WorkItem) error {
	me := w.ActorID()
	if a := wi.Running(); a != nil && a.ActorID == me && (wi.LeaseHolder == nil || *wi.LeaseHolder == me) {
		return nil
	}
	name := func(id domain.ActorID) string {
		if who, err := w.People(ctx); err == nil {
			return who.Show(id)
		}
		return string(id)
	}
	// The latest attempt by someone else, since the actor's own.
	var after domain.ActorID
	had := false
	for _, a := range wi.Attempts {
		if a.ActorID == me {
			had, after = true, ""
		} else {
			after = a.ActorID
		}
	}
	const advice = "Nothing was recorded. Stop working on it, or it is done twice; if you have something that helps, leave it as a comment or an attached file"
	switch {
	case had && wi.LeaseHolder != nil && *wi.LeaseHolder != me:
		return &lostTurnError{fmt.Sprintf("you no longer hold %s: %s has taken it over. %s", DisplayID(wi), name(*wi.LeaseHolder), advice)}
	case had && after != "" && slices.ContainsFunc(wi.Attempts, func(a domain.ExecutionAttempt) bool { return a.ActorID == after && a.Status == "completed" }):
		return &lostTurnError{fmt.Sprintf("you no longer hold %s: %s took it over and has finished it. %s", DisplayID(wi), name(after), advice)}
	case wi.Interrupted() != nil: // someone else's
		return &lostTurnError{fmt.Sprintf("you do not hold %s: %s was working on it and was interrupted. To take it over, lease it first", DisplayID(wi), name(wi.Interrupted().ActorID))}
	}
	return nil // whatever else is wrong, the caller finds
}
