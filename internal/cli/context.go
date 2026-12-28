package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/workops"
	"github.com/spf13/cobra"
)

func indent(text string) string {
	return "      " + strings.ReplaceAll(strings.TrimSpace(text), "\n", "\n      ")
}

func itemRef(wi *domain.WorkItem) string { return workops.ItemRef(wi) }

func waitingRefs(q *domain.Queue, id domain.WorkItemID) []string {
	var refs []string
	for _, on := range q.WaitingFor(id) {
		refs = append(refs, itemRef(on))
	}
	return refs
}

// stateNote says why an unfinished item cannot be picked up or, if it can,
// what to know before starting it.
func stateNote(q *domain.Queue, wi *domain.WorkItem, who *domain.People) string {
	waiting := q.WaitingFor(wi.ID)
	switch {
	case q.IsDone(wi):
		return ""
	case wi.LeaseHolder != nil:
		what := "leased by"
		if wi.CurrentAttempt != nil {
			what = "in progress by"
		}
		return fmt.Sprintf("%s %s until %s", what, who.Show(*wi.LeaseHolder), wi.LeaseExpiresAt.Format(time.TimeOnly))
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
	var notes []string
	if a := wi.Interrupted(); a != nil {
		notes = append(notes, "started by "+who.Show(a.ActorID)+", then interrupted")
	}
	switch n := len(q.HoldsUp(wi.ID)); {
	case n == 1:
		notes = append(notes, "1 other item waits for this")
	case n > 1:
		notes = append(notes, fmt.Sprintf("%d other items wait for this", n))
	}
	return strings.Join(notes, "; ")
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
	{"Record what you learn:", "comment observe finding finding-retract attach download detach"},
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

// nowReady is a line that names the items an action made ready, if any.
func nowReady(freed []string) string {
	if len(freed) == 0 {
		return ""
	}
	return "Now ready: " + strings.Join(freed, ", ") + "\n"
}

// printReady prints the ready items with what one needs to choose and to start,
// and says what else there is: found is how many are ready, items are all open.
func printReady(ctx context.Context, w *workops.WorkOps, q *domain.Queue, items, ready []domain.WorkItem, found int) error {
	who, err := w.People(ctx)
	if err != nil {
		return err
	}
	for i := range ready {
		wi := &ready[i]
		note := stateNote(q, wi, who)
		if note != "" {
			note = "  (" + note + ")"
		}
		printItem(wi, note)
		body, cut := excerpt(wi.Body)
		if body != "" {
			fmt.Println(indent(body))
		}
		if more := moreAbout(wi, cut); more != "" {
			fmt.Printf("      More in dits work show %s: %s\n", workItemDisplayID(wi), more)
		}
	}
	if n := found - len(ready); n > 0 {
		fmt.Printf("%d more ready. List all with: dits work ready -n 0\n", n)
	}
	var working, other int
	for i := range items {
		switch wi := &items[i]; {
		case q.IsDone(wi) || q.IsReady(wi):
		case wi.LeaseHolder != nil:
			working++
		default:
			other++
		}
	}
	if working+other > 0 {
		fmt.Printf("Not ready: %d leased, %d waiting for something. See who and what with: dits work list\n", working, other)
	}
	return nil
}

// excerpt cuts a long text at the end of a line or word.
func excerpt(text string) (short string, cut bool) {
	const maxLines, maxRunes = 12, 800
	short = strings.TrimSpace(text)
	if lines := strings.SplitN(short, "\n", maxLines+1); len(lines) > maxLines {
		short, cut = strings.Join(lines[:maxLines], "\n"), true
	}
	if r := []rune(short); len(r) > maxRunes {
		short, cut = string(r[:maxRunes]), true
		if i := strings.LastIndexAny(short, " \n"); i > 0 {
			short = short[:i]
		}
	}
	if cut {
		short += " …"
	}
	return short, cut
}

// moreAbout names what an item holds that ready does not show.
func moreAbout(wi *domain.WorkItem, bodyCut bool) string {
	var more []string
	if bodyCut {
		more = append(more, "the full description")
	}
	earlier := len(wi.Attempts)
	if wi.LeaseHolder != nil && wi.Running() != nil {
		earlier--
	}
	for _, c := range []struct {
		n    int
		what string
	}{
		{earlier, "earlier attempt"}, {len(wi.Comments), "comment"}, {len(wi.Artifacts), "file"},
		{len(wi.Plans), "plan"}, {len(wi.Findings), "finding"}, {len(wi.Observations), "observation"}, {len(wi.Reviews), "review"},
	} {
		switch {
		case c.n == 1:
			more = append(more, "1 "+c.what)
		case c.n > 1:
			more = append(more, fmt.Sprintf("%d %ss", c.n, c.what))
		}
	}
	return strings.Join(more, ", ")
}
