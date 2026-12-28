package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/lenulus/dits/internal/domain"
)

// ClaimRequest asks the server for a lease. Events are those that take it, all
// for one work item, in order.
type ClaimRequest struct {
	ProjectKey string             `json:"project_key"`
	NodeID     domain.NodeID      `json:"node_id"`
	ActorID    domain.ActorID     `json:"actor_id,omitempty"`
	PublicKey  string             `json:"public_key,omitempty"`
	Names      []domain.ActorName `json:"actor_names,omitempty"`
	Events     []domain.Event     `json:"events"`
}

var (
	// ErrClaimStale means that the server knows changes to the item that the
	// client does not: it must sync and look again.
	ErrClaimStale = errors.New("the item has changed on the server")
	// ErrClaimUnsupported means that the server is too old to grant leases.
	ErrClaimUnsupported = errors.New("the server cannot grant leases")
)

// HandleClaim grants a lease, or refuses it without storing anything. Two
// clients that lease an item without asking both believe they have it until
// they sync. Calls must not overlap, nor overlap with HandleSync.
func (e *Engine) HandleClaim(ctx context.Context, req ClaimRequest) error {
	return e.atomically(ctx, func(e *Engine) error { return e.handleClaim(ctx, req) })
}

func (e *Engine) handleClaim(ctx context.Context, req ClaimRequest) error {
	if len(req.Events) == 0 {
		return errors.New("a claim needs events")
	}
	if _, err := e.checkProject(ctx, req.ProjectKey); err != nil {
		return err
	}
	id := req.Events[0].WorkItemID
	leases := false
	for _, evt := range req.Events {
		if evt.WorkItemID != id {
			return errors.New("a claim is for one work item")
		}
		switch evt.Type {
		case domain.EventWorkLeased:
			leases = true
		case domain.EventWorkExecutionAbandoned:
		default:
			return fmt.Errorf("a claim cannot hold %s", evt.Type)
		}
	}
	if !leases {
		return errors.New("a claim must lease the item")
	}

	as := SyncRequest{NodeID: req.NodeID, ActorID: req.ActorID, PublicKey: req.PublicKey, Names: req.Names}
	if err := e.saveNames(ctx, as.Names); err != nil {
		return err
	}
	if as.ActorID != "" && as.PublicKey != "" {
		if err := e.registerActor(ctx, as); err != nil && e.signatureMode == SignatureModeReject {
			return fmt.Errorf("registering actor: %w", err)
		}
	}
	if err := e.registerNamed(ctx, as); err != nil {
		return err
	}
	if e.signatureMode != SignatureModeIgnore {
		if err := e.verifyEventSignatures(ctx, req.Events); err != nil {
			return err
		}
	}

	// Only a client that has seen everything here can tell that the item is
	// free. It also makes the lease follow all that happened before, so that no
	// earlier lease can win over it.
	heads, err := e.db.GetHeads(ctx, id)
	if err != nil {
		return err
	}
	if len(heads) == 0 {
		return ErrClaimStale
	}
	for _, h := range heads {
		if !slices.Contains(req.Events[0].ParentEventIDs, h) {
			return ErrClaimStale
		}
	}
	// Nor may it have changes that are not here yet. Older clients
	// also name older events as parents: those are known, and do no harm.
	for _, p := range req.Events[0].ParentEventIDs {
		if evt, err := e.db.GetEvent(ctx, p); err != nil {
			return err
		} else if evt == nil || evt.WorkItemID != id {
			return ErrClaimStale
		}
	}

	wi, err := e.db.GetWorkItem(ctx, id)
	if err != nil {
		return err
	}
	if wi == nil {
		return ErrClaimStale
	}
	for i, evt := range req.Events {
		if i > 0 && !slices.Equal(evt.ParentEventIDs, []domain.EventID{req.Events[i-1].ID}) {
			return errors.New("a claim's events must follow each other")
		}
		if err := domain.ValidateProtocolFull(evt, wi, func(string) bool { return true }); err != nil {
			return err
		}
		if err := domain.ApplyEvent(wi, evt); err != nil {
			return err
		}
	}
	if err := e.db.AppendEvents(ctx, req.Events); err != nil {
		return err
	}
	return e.rematerialize(ctx, id)
}

// Ingest stores events that are already agreed on, such as a granted claim.
func (e *Engine) Ingest(ctx context.Context, events []domain.Event) error {
	return e.atomically(ctx, func(e *Engine) error { return e.ingest(ctx, events) })
}

func (e *Engine) ingest(ctx context.Context, events []domain.Event) error {
	if err := e.db.AppendEvents(ctx, events); err != nil {
		return err
	}
	ids, err := e.db.GetAffectedWorkItemIDs(ctx, events)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := e.rematerialize(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// Claim asks the server for a lease.
func (c *Client) Claim(ctx context.Context, req *ClaimRequest) error {
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	body, err := c.Do(ctx, http.MethodPost, "/api/v1/claim", "application/json", bytes.NewReader(data))
	var status *StatusError
	if errors.As(err, &status) {
		switch status.Code {
		case http.StatusConflict:
			return ErrClaimStale
		case http.StatusNotFound, http.StatusMethodNotAllowed:
			return ErrClaimUnsupported
		}
	}
	if err != nil {
		return err
	}
	return body.Close()
}

// StatusError is a refusal by the server.
type StatusError struct {
	Code    int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("server returned %d: %s", e.Code, e.Message)
}
