package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lenulus/pf/internal/domain"
	"github.com/lenulus/pf/internal/workops"
)

// actorName is an actor's ID, or "you".
func actorName(id, me domain.ActorID) string {
	if id == me {
		return "you"
	}
	return string(id)
}

func indent(text string) string {
	return "      " + strings.ReplaceAll(strings.TrimSpace(text), "\n", "\n      ")
}

// itemRef names an item so that its ID need not be looked up.
func itemRef(wi *domain.WorkItem) string {
	return fmt.Sprintf("%s %q (%s)", workItemDisplayID(wi), wi.Title, wi.Status)
}

func waitingRefs(q *domain.Queue, id domain.WorkItemID) []string {
	var refs []string
	for _, on := range q.WaitingFor(id) {
		refs = append(refs, itemRef(on))
	}
	return refs
}

// relationLines lists an item's relations, those recorded on the other item
// included.
func relationLines(q *domain.Queue, wi *domain.WorkItem) []string {
	var lines []string
	for _, r := range q.Relations(wi.ID) {
		target := string(r.TargetWorkItem)
		if other := q.Item(r.TargetWorkItem); other != nil {
			target = itemRef(other)
		}
		lines = append(lines, r.Type+" "+target)
	}
	return lines
}

// stateNote says why an unfinished item cannot be picked up, or "" if it can.
func stateNote(q *domain.Queue, wi *domain.WorkItem, me domain.ActorID) string {
	waiting := q.WaitingFor(wi.ID)
	switch {
	case q.IsDone(wi):
		return ""
	case wi.LeaseHolder != nil:
		return fmt.Sprintf("leased by %s until %s", actorName(*wi.LeaseHolder, me), wi.LeaseExpiresAt.Format(time.TimeOnly))
	case wi.Blocked:
		return "blocked: " + wi.BlockedReason
	case wi.CompletedAttempt != nil:
		return "completed; close it if the result is accepted"
	case wi.FailedAttempt != nil:
		return "failed; reopen it to try again"
	case len(waiting) > 0:
		ids := make([]string, len(waiting))
		for i, on := range waiting {
			ids[i] = workItemDisplayID(on)
		}
		return "waits for " + strings.Join(ids, ", ")
	}
	return ""
}

// readyAfter lists the items that are ready now and were not in before.
func readyAfter(ctx context.Context, w *workops.WorkOps, before *domain.Queue) ([]string, error) {
	now, err := w.Queue(ctx)
	if err != nil {
		return nil, err
	}
	freed := []string{}
	for _, wi := range now.Ready(now.Items()) {
		if old := before.Item(wi.ID); old != nil && !before.IsReady(old) {
			freed = append(freed, workItemDisplayID(&wi))
		}
	}
	return freed, nil
}
