package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"time"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/store"
)

// A project has a head for each item, a short ID for each and a name for each
// actor. Sending all of them with every sync would cost more the longer a
// project runs. So both sides remember what they agreed on in the last sync, and
// name it by its digest: a request with Agreed holds only what is new since.
// If the server remembers something else (its answer was lost, or it is another
// server), it asks for a full request.

// Restart prepares a full request after an answer with Forgotten set. The
// server's heads tell which events it lacks.
func (e *Engine) Restart(ctx context.Context, server domain.NodeID, resp *SyncResponse) error {
	return e.atomically(ctx, func(e *Engine) error {
		if err := e.db.SetRemoteHeads(ctx, server, resp.Heads); err != nil {
			return err
		}
		return e.db.SetSyncState(ctx, server, store.SyncState{})
	})
}

func digest(lines []string) string {
	slices.Sort(lines)
	h := sha256.New()
	for _, l := range lines {
		fmt.Fprintf(h, "%q\n", l)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func headsDigest(heads []domain.EventID) string {
	lines := make([]string, len(heads))
	for i, h := range heads {
		lines[i] = string(h)
	}
	return digest(lines)
}

func namesDigest(names []domain.ActorName) string {
	lines := make([]string, len(names))
	for i, n := range names {
		lines[i] = fmt.Sprintf("%s %s %s", n.ActorID, n.Name, n.NamedAt.UTC().Format(time.RFC3339Nano))
	}
	return digest(lines)
}

// sharedIDsDigest leaves out items that one side alone has.
func sharedIDsDigest(ids map[domain.WorkItemID]domain.SharedID, except map[domain.WorkItemID]bool) string {
	var lines []string
	for item, id := range ids {
		if !except[item] {
			lines = append(lines, fmt.Sprintf("%s %s", item, id))
		}
	}
	return digest(lines)
}

// without returns what is in all but not in some.
func without(all, some []domain.EventID) []domain.EventID {
	in := make(map[domain.EventID]bool, len(some))
	for _, h := range some {
		in[h] = true
	}
	out := []domain.EventID{}
	for _, h := range all {
		if !in[h] {
			out = append(out, h)
		}
	}
	return out
}

func itemsOf(events []domain.Event) map[domain.WorkItemID]bool {
	items := make(map[domain.WorkItemID]bool)
	for _, evt := range events {
		items[evt.WorkItemID] = true
	}
	return items
}

// shorten leaves out of a request what the server knows since the last sync.
func (e *Engine) shorten(ctx context.Context, req *SyncRequest, server domain.NodeID, remoteHeads []domain.EventID) error {
	state, err := e.db.GetSyncState(ctx, server)
	if err != nil || state.Heads == "" || state.Heads != headsDigest(remoteHeads) {
		return err
	}
	ids, err := e.db.GetSharedIDs(ctx)
	if err != nil {
		return err
	}
	names := namesDigest(req.Names)
	if names == state.Names {
		req.Names = nil
	}
	req.Agreed = &Agreed{Heads: state.Heads, SharedIDs: sharedIDsDigest(ids, itemsOf(req.Events)), Names: names}
	req.Heads = without(req.Heads, remoteHeads)
	return nil
}

// complete adds to a short request the heads that it leaves out. It returns
// false if the last sync is remembered differently here.
func (e *Engine) complete(ctx context.Context, req *SyncRequest) (before []domain.EventID, ok bool, err error) {
	if req.Agreed == nil {
		return nil, true, nil
	}
	before, err = e.db.GetRemoteHeads(ctx, req.NodeID)
	if err != nil || headsDigest(before) != req.Agreed.Heads {
		return nil, false, err
	}
	req.Heads = slices.Concat(before, req.Heads)
	return before, true, nil
}

// shortenResponse leaves out what the client has, as its request shows.
func shortenResponse(resp *SyncResponse, req SyncRequest, before []domain.EventID) {
	resp.State = headsDigest(resp.Heads)
	if req.Agreed == nil {
		return
	}
	resp.Since = req.Agreed.Heads
	resp.HeadsRemoved = without(before, resp.Heads)
	resp.Heads = without(resp.Heads, before)
	if namesDigest(resp.Names) == req.Agreed.Names {
		resp.Names = nil
	}

	// Items new to one side: the client could not count their short IDs.
	changed := itemsOf(req.Events)
	for _, evt := range resp.Events {
		if evt.Type == domain.EventWorkCreated {
			changed[evt.WorkItemID] = true
		}
	}
	if sharedIDsDigest(resp.SharedIDs, changed) != req.Agreed.SharedIDs {
		return // the client has a wrong one somewhere: send them all
	}
	for item := range resp.SharedIDs {
		if !changed[item] {
			delete(resp.SharedIDs, item)
		}
	}
}

// remember stores what a sync agreed on.
func (e *Engine) remember(ctx context.Context, server domain.NodeID, resp *SyncResponse) error {
	heads := resp.Heads
	if resp.Since != "" {
		state, err := e.db.GetSyncState(ctx, server)
		if err != nil {
			return err
		}
		if state.Heads != resp.Since {
			// Another process synced meanwhile. What this response says is
			// relative to something that is gone; the next sync is a full one.
			return e.db.SetSyncState(ctx, server, store.SyncState{})
		}
		before, err := e.db.GetRemoteHeads(ctx, server)
		if err != nil {
			return err
		}
		heads = append(without(before, resp.HeadsRemoved), resp.Heads...)
	}
	if err := e.db.SetRemoteHeads(ctx, server, heads); err != nil {
		return err
	}
	names, err := e.db.GetActorNames(ctx)
	if err != nil {
		return err
	}
	return e.db.SetSyncState(ctx, server, store.SyncState{
		Heads: resp.State, // empty from servers that only take full requests
		Names: namesDigest(names),
	})
}
