package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lenulus/pf/internal/domain"
	"github.com/lenulus/pf/internal/workops"
	"github.com/spf13/cobra"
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

// stateNote says why an unfinished item cannot be picked up or, if it can,
// how many others cannot start before it is done.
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
		return "completed, not closed"
	case wi.FailedAttempt != nil:
		return "failed; reopen it to try again"
	case len(waiting) > 0:
		ids := make([]string, len(waiting))
		for i, on := range waiting {
			ids[i] = workItemDisplayID(on)
		}
		return "waits for " + strings.Join(ids, ", ")
	}
	if n := len(q.HoldsUp(wi.ID)); n > 0 {
		if n == 1 {
			return "1 other item waits for this"
		}
		return fmt.Sprintf("%d other items wait for this", n)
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

// percent is progress for display, or "" if none was given.
func percent(p float64) string {
	if p == 0 {
		return ""
	}
	return fmt.Sprintf("[%.0f%%] ", p*100)
}

// workGroups orders the work commands by purpose in the help.
var workGroups = []struct{ title, commands string }{
	{"Find work:", "inbox ready list show"},
	{"Do work:", "lease start checkpoint complete fail close reopen lease-renew lease-release"},
	{"Record what you learn:", "comment observe finding attach detach"},
	{"Plan and organize:", "create priority link unlink block unblock status assign unassign label-add label-remove"},
	{"Ask others, and answer them:", "handoff handoff-accept handoff-reject plan plan-accept plan-reject review review-complete " +
		"eval-request eval-complete retain discard"},
	{"Private notes, never synced:", "annotate annotations annotate-delete private-label-add private-label-remove"},
}

func groupWorkCommands() {
	cobra.EnableCommandSorting = false
	byName := map[string]*cobra.Command{}
	for _, c := range workCmd.Commands() {
		byName[c.Name()] = c
	}
	for _, g := range workGroups {
		workCmd.AddGroup(&cobra.Group{ID: g.title, Title: g.title})
		for _, name := range strings.Fields(g.commands) {
			byName[name].GroupID = g.title
			workCmd.RemoveCommand(byName[name]) // to add it again in this order
			workCmd.AddCommand(byName[name])
			delete(byName, name)
		}
	}
}
