// Package workops contains the shared business logic for DITS work-item
// operations. Both the `dits` CLI and the `dits-mcp` MCP server are thin
// front-ends over this package: they do I/O (flag parsing / JSON-RPC) and
// then delegate the actual event construction, validation, signing,
// appending, and materialization to the methods here.
//
// All mutating methods return the updated WorkItem (after reduction) plus
// any auxiliary IDs (attempt, lease, eval, artifact, handoff, review)
// generated along the way via a small result struct so callers can render
// both human and JSON output without re-reading state.
package workops

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lenulus/dits/internal/blob"
	"github.com/lenulus/dits/internal/crypto"
	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/logging"
	"github.com/lenulus/dits/internal/project"
	"github.com/lenulus/dits/internal/store"
)

// WorkOps wraps an open project and exposes high-level work-item operations.
// Callers are responsible for closing the underlying project (Close()).
type WorkOps struct {
	Proj *project.Project
	// OnNotice, if set, gets messages for the user that are not part of a result.
	OnNotice func(string)
	// Shared is whether the last change to who works on what reached the server.
	Shared bool
	// OnWait, if set, is called when LeaseNext finds nothing free and waits.
	OnWait func(time.Duration)

	// AcceptForged makes Sync take events with an invalid signature too.
	AcceptForged bool
	logger       *slog.Logger
	model        string // see Options
}

// Logger returns the configured logger, never nil.
func (w *WorkOps) Logger() *slog.Logger {
	if w.logger != nil {
		return w.logger
	}
	return logging.Discard()
}

// SetLogger replaces the logger used for event-emission and warning logs.
func (w *WorkOps) SetLogger(l *slog.Logger) {
	if l != nil {
		w.logger = l
	}
}

// Options say which project to open, and who acts.
type Options struct {
	Dir   string // where to look for the project; default: the current directory
	Agent string // default: $DITS_AGENT, else the git worktree, else the project's owner
	Model string // the model the agent runs on, for the record; default: $DITS_MODEL
}

// Open finds the project and opens it. Callers must defer w.Shutdown().
func Open(o Options) (*WorkOps, error) {
	ctx := context.Background()
	root, worktree, err := project.Locate(cmp.Or(o.Dir, "."))
	if err != nil {
		return nil, err
	}
	if o.Dir != "" && worktree == "" {
		// The project was given, but the agent may work in one of its worktrees.
		if here, name, err := project.Locate("."); err == nil && here == root {
			worktree = name
		}
	}
	w, err := OpenAt(root)
	if err != nil {
		return nil, err
	}
	w.model = cmp.Or(o.Model, os.Getenv(ModelEnv))
	if agent := cmp.Or(o.Agent, os.Getenv(project.AgentEnv), worktree); agent != "" {
		if err := w.useAgent(ctx, agent); err != nil {
			w.Shutdown()
			return nil, err
		}
	}
	return w, nil
}

// OpenAt opens the project in exactly this directory, as its owner.
func OpenAt(root string) (*WorkOps, error) {
	p, err := project.Load(root)
	if err != nil {
		return nil, err
	}
	return &WorkOps{Proj: p}, nil
}

// Shutdown releases the underlying database.
func (w *WorkOps) Shutdown() error {
	if w == nil || w.Proj == nil {
		return nil
	}
	return w.Proj.DB.Close()
}

// ActorID returns the configured actor for this project.
func (w *WorkOps) ActorID() domain.ActorID { return w.Proj.Config.ActorID }

// LoadMeta fetches the current meta config, erroring if none exists.
func (w *WorkOps) LoadMeta(ctx context.Context) (*domain.MetaConfig, error) {
	meta, err := w.Proj.DB.GetCurrentMeta(ctx)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, fmt.Errorf("no meta configuration found")
	}
	return meta, nil
}

// SignEvent adds where the event comes from, and signs it if the project has a
// private key.
func (w *WorkOps) SignEvent(e *domain.Event) error {
	if e.EmittedBy == nil {
		e.EmittedBy = w.emittedBy()
	}
	if k := w.Proj.PrivKey(); k != nil {
		return crypto.SignEvent(e, w.Proj.Config.ProjectKey, k)
	}
	return nil
}

// ResolveWorkItem resolves by shared ID or work item ID.
func (w *WorkOps) ResolveWorkItem(ctx context.Context, ref string) (*domain.WorkItem, error) {
	wi, err := w.Proj.DB.GetWorkItemBySharedID(ctx, domain.SharedID(ref))
	if err != nil {
		return nil, err
	}
	if wi != nil {
		return wi, nil
	}
	wi, err = w.Proj.DB.GetWorkItem(ctx, domain.WorkItemID(ref))
	if err != nil {
		return nil, err
	}
	if wi != nil {
		return wi, nil
	}
	return nil, fmt.Errorf("work item not found: %s", ref)
}

// AppendAndMaterialize validates, signs, appends, and re-reduces an event.
//
// Logs one INFO line per event with type/work_item/event_id/actor_id and any
// kind-specific allocated IDs (lease_id, attempt_id, eval_id, ...). On
// failure logs ERROR with err. The middleware-injected request_id flows
// through ctx so the line stitches into the per-tool-call request stream.
func (w *WorkOps) AppendAndMaterialize(ctx context.Context, workItemID domain.WorkItemID, event domain.Event) (*domain.WorkItem, error) {
	return locked(w, ctx, func(ctx context.Context) (*domain.WorkItem, error) {
		existing, _ := w.Proj.DB.GetWorkItem(ctx, workItemID)

		hasEvent := func(key string) bool {
			allEvents, err := w.Proj.DB.GetEventsForWorkItem(ctx, workItemID)
			if err != nil {
				return false
			}
			for _, e := range allEvents {
				evtKey := domain.EventLookupKey(e.Type, string(e.ID))
				if evtKey == key {
					return true
				}
				if payloadKey := extractPayloadRefKey(e); payloadKey == key {
					return true
				}
			}
			return false
		}

		log := w.Logger()
		if err := domain.ValidateProtocolFull(event, existing, hasEvent); err != nil {
			var other *domain.NotHolderError
			if errors.As(err, &other) {
				return nil, w.explainNotHolder(ctx, other)
			}
			log.ErrorContext(ctx, "event rejected",
				slog.String("type", string(event.Type)),
				slog.String("work_item", string(workItemID)),
				slog.String("event_id", string(event.ID)),
				slog.String("actor_id", string(event.ActorID)),
				slog.Any("err", err),
			)
			return nil, err
		}
		if err := w.SignEvent(&event); err != nil {
			log.ErrorContext(ctx, "event sign failed",
				slog.String("type", string(event.Type)),
				slog.String("work_item", string(workItemID)),
				slog.String("event_id", string(event.ID)),
				slog.Any("err", err),
			)
			return nil, fmt.Errorf("signing event: %w", err)
		}
		if err := w.Proj.DB.AppendEvents(ctx, []domain.Event{event}); err != nil {
			log.ErrorContext(ctx, "event append failed",
				slog.String("type", string(event.Type)),
				slog.String("work_item", string(workItemID)),
				slog.String("event_id", string(event.ID)),
				slog.Any("err", err),
			)
			return nil, fmt.Errorf("appending event: %w", err)
		}

		events, err := w.Proj.DB.GetEventsForWorkItem(ctx, workItemID)
		if err != nil {
			log.ErrorContext(ctx, "event reload failed",
				slog.String("work_item", string(workItemID)),
				slog.Any("err", err),
			)
			return nil, err
		}
		ordered := domain.CausalOrder(events)
		wi, err := domain.Reduce(ordered)
		if err != nil {
			log.ErrorContext(ctx, "reduce failed",
				slog.String("work_item", string(workItemID)),
				slog.Any("err", err),
			)
			return nil, err
		}

		existing2, _ := w.Proj.DB.GetWorkItem(ctx, workItemID)
		if existing2 != nil && existing2.SharedID != "" {
			wi.SharedID = existing2.SharedID
		}
		if err := w.Proj.DB.UpsertWorkItem(ctx, wi); err != nil {
			log.ErrorContext(ctx, "upsert failed",
				slog.String("work_item", string(workItemID)),
				slog.Any("err", err),
			)
			return nil, err
		}

		attrs := []any{
			slog.String("type", string(event.Type)),
			slog.String("work_item", string(workItemID)),
			slog.String("event_id", string(event.ID)),
			slog.String("actor_id", string(event.ActorID)),
		}
		for _, a := range eventPayloadAttrs(event) {
			attrs = append(attrs, a)
		}
		log.InfoContext(ctx, "event appended", attrs...)
		return wi, nil
	})
}

// eventPayloadAttrs extracts the kind-specific allocated IDs from an event
// payload (lease_id, attempt_id, eval_id, handoff_id, review_id) so the
// "event appended" log line carries them as discrete fields.
func eventPayloadAttrs(e domain.Event) []slog.Attr {
	var out []slog.Attr
	switch e.Type {
	case domain.EventWorkLeased:
		var p domain.LeasedPayload
		if json.Unmarshal(e.Payload, &p) == nil {
			out = append(out, slog.String("lease_id", string(p.LeaseID)))
		}
	case domain.EventWorkLeaseRenewed:
		var p domain.LeaseRenewedPayload
		if json.Unmarshal(e.Payload, &p) == nil {
			out = append(out, slog.String("lease_id", string(p.LeaseID)))
		}
	case domain.EventWorkExecutionStarted:
		var p domain.ExecutionStartedPayload
		if json.Unmarshal(e.Payload, &p) == nil {
			out = append(out, slog.String("attempt_id", string(p.AttemptID)))
		}
	case domain.EventWorkCheckpointed:
		var p domain.CheckpointedPayload
		if json.Unmarshal(e.Payload, &p) == nil {
			out = append(out, slog.String("attempt_id", string(p.AttemptID)))
		}
	case domain.EventWorkExecutionCompleted:
		var p domain.ExecutionCompletedPayload
		if json.Unmarshal(e.Payload, &p) == nil {
			out = append(out, slog.String("attempt_id", string(p.AttemptID)))
		}
	case domain.EventWorkExecutionFailed:
		var p domain.ExecutionFailedPayload
		if json.Unmarshal(e.Payload, &p) == nil {
			out = append(out, slog.String("attempt_id", string(p.AttemptID)))
		}
	case domain.EventWorkEvalRequested:
		var p domain.EvalRequestedPayload
		if json.Unmarshal(e.Payload, &p) == nil {
			out = append(out, slog.String("eval_id", string(p.EvalID)))
		}
	case domain.EventWorkEvalCompleted:
		var p domain.EvalCompletedPayload
		if json.Unmarshal(e.Payload, &p) == nil {
			out = append(out, slog.String("eval_id", string(p.EvalID)))
		}
	case domain.EventWorkHandedOff:
		var p domain.HandedOffPayload
		if json.Unmarshal(e.Payload, &p) == nil {
			out = append(out, slog.String("handoff_id", string(p.HandoffID)))
		}
	case domain.EventWorkReviewRequested:
		var p domain.ReviewRequestedPayload
		if json.Unmarshal(e.Payload, &p) == nil {
			out = append(out, slog.String("review_id", string(p.ReviewID)))
		}
	}
	return out
}

func extractPayloadRefKey(e domain.Event) string {
	switch e.Type {
	case domain.EventWorkPlanProposed:
		return domain.EventLookupKey(domain.EventWorkPlanProposed, string(e.ID))
	case domain.EventWorkReviewRequested:
		var p domain.ReviewRequestedPayload
		if json.Unmarshal(e.Payload, &p) == nil {
			return domain.EventLookupKey(domain.EventWorkReviewRequested, string(p.ReviewID))
		}
	case domain.EventWorkEvalRequested:
		var p domain.EvalRequestedPayload
		if json.Unmarshal(e.Payload, &p) == nil {
			return domain.EventLookupKey(domain.EventWorkEvalRequested, string(p.EvalID))
		}
	case domain.EventWorkHandedOff:
		var p domain.HandedOffPayload
		if json.Unmarshal(e.Payload, &p) == nil {
			return domain.EventLookupKey(domain.EventWorkHandedOff, string(p.HandoffID))
		}
	}
	return ""
}

// ---------- Read operations ----------

// ListWorkItems returns matching items; if includeClosed is false, closed items are filtered out.
func (w *WorkOps) ListWorkItems(ctx context.Context, filter store.WorkItemFilter, includeClosed bool) ([]domain.WorkItem, error) {
	items, err := w.Proj.DB.ListWorkItems(ctx, filter)
	if err != nil {
		return nil, err
	}
	if includeClosed {
		return items, nil
	}
	var out []domain.WorkItem
	for _, wi := range items {
		if wi.Status != "closed" {
			out = append(out, wi)
		}
	}
	return out, nil
}

// Queue loads every item to decide which are ready.
func (w *WorkOps) Queue(ctx context.Context) (*domain.Queue, error) {
	meta, err := w.LoadMeta(ctx)
	if err != nil {
		return nil, err
	}
	items, err := w.ListWorkItems(ctx, store.WorkItemFilter{}, true)
	if err != nil {
		return nil, err
	}
	return domain.NewQueue(items, meta), nil
}

// GetEvents returns all events for a work item (raw, unordered).
func (w *WorkOps) GetEvents(ctx context.Context, id domain.WorkItemID) ([]domain.Event, error) {
	return w.Proj.DB.GetEventsForWorkItem(ctx, id)
}

// ---------- Mutating operations ----------

// CreateResult carries the new work item plus its allocated shared ID.
type CreateResult struct {
	WorkItem *domain.WorkItem
	SharedID domain.SharedID
}

// CreateInput describes a new work item. Parent and DependsOn take any
// reference that ResolveWorkItem does.
type CreateInput struct {
	Kind, Title, Body string
	Labels            []string
	Priority          string
	Parent            string
	DependsOn         []string
}

// Create creates a new work item with its priority and relations. Everything
// is checked first, so that a mistake does not leave half an item behind.
func (w *WorkOps) Create(ctx context.Context, in CreateInput) (*CreateResult, error) {
	meta, err := w.LoadMeta(ctx)
	if err != nil {
		return nil, err
	}
	type change struct {
		etype   domain.EventType
		payload any
	}
	var changes []change
	if in.Priority != "" {
		changes = append(changes, change{domain.EventWorkPrioritySet, domain.PrioritySetPayload{Priority: in.Priority}})
	}
	link := func(relation, ref string) error {
		target, err := w.ResolveWorkItem(ctx, ref)
		if err != nil {
			return err
		}
		changes = append(changes, change{domain.EventWorkLinked, domain.RelationPayload{RelationType: relation, TargetWorkItem: target.ID}})
		return nil
	}
	if in.Parent != "" {
		if err := link("child_of", in.Parent); err != nil {
			return nil, fmt.Errorf("parent: %w", err)
		}
	}
	for _, ref := range in.DependsOn {
		if err := link("depends_on", ref); err != nil {
			return nil, fmt.Errorf("depends on: %w", err)
		}
	}
	for _, c := range changes {
		if err := domain.ValidateEvent(domain.Event{Type: c.etype, Payload: domain.MustMarshalPayload(c.payload)}, meta); err != nil {
			return nil, fmt.Errorf("validation: %w", err)
		}
	}
	res, err := w.CreateWorkItem(ctx, in.Kind, in.Title, in.Body, in.Labels)
	if err != nil {
		return nil, err
	}
	for _, c := range changes {
		wi, err := w.simpleEvent(ctx, res.WorkItem.ID, c.etype, c.payload, true)
		if err != nil {
			return nil, fmt.Errorf("created %s, but: %w", res.SharedID, err)
		}
		wi.SharedID = res.SharedID
		res.WorkItem = wi
	}
	return res, nil
}

// SetPriority changes an item's priority to one the project defines.
func (w *WorkOps) SetPriority(ctx context.Context, id domain.WorkItemID, priority string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkPrioritySet, domain.PrioritySetPayload{Priority: priority}, true)
}

// CreateWorkItem creates a new work item with optional labels.
func (w *WorkOps) CreateWorkItem(ctx context.Context, kind, title, body string, labels []string) (*CreateResult, error) {
	return locked(w, ctx, func(ctx context.Context) (*CreateResult, error) {
		if title == "" {
			return nil, fmt.Errorf("title is required")
		}
		if kind == "" {
			kind = "task"
		}
		meta, err := w.LoadMeta(ctx)
		if err != nil {
			return nil, err
		}

		for _, l := range labels {
			e := domain.Event{Type: domain.EventWorkLabelAdded, Payload: domain.MustMarshalPayload(domain.LabelPayload{LabelSlug: l})}
			if err := domain.ValidateEvent(e, meta); err != nil {
				return nil, fmt.Errorf("validation: %w", err)
			}
		}

		payload := domain.WorkCreatedPayload{Title: title, Body: body, Kind: kind}
		if s := meta.InitialStatus(kind); s != "open" {
			payload.Status = s
		}
		workItemID := domain.NewWorkItemID()
		now := time.Now().UTC()
		event := domain.Event{
			ID:          domain.NewEventID(),
			WorkItemID:  workItemID,
			Type:        domain.EventWorkCreated,
			MetaVersion: meta.Version,
			ActorID:     w.Proj.Config.ActorID,
			Timestamp:   now,
			Payload:     domain.MustMarshalPayload(payload),
		}
		if err := domain.ValidateEvent(event, meta); err != nil {
			return nil, fmt.Errorf("validation: %w", err)
		}
		if err := w.SignEvent(&event); err != nil {
			return nil, fmt.Errorf("signing: %w", err)
		}
		if err := w.Proj.DB.AppendEvents(ctx, []domain.Event{event}); err != nil {
			return nil, fmt.Errorf("appending event: %w", err)
		}

		for _, l := range labels {
			heads, _ := w.Proj.DB.GetHeads(ctx, workItemID)
			labelEvt := domain.Event{
				ID:             domain.NewEventID(),
				WorkItemID:     workItemID,
				Type:           domain.EventWorkLabelAdded,
				ParentEventIDs: heads,
				MetaVersion:    meta.Version,
				ActorID:        w.Proj.Config.ActorID,
				Timestamp:      time.Now().UTC(),
				Payload:        domain.MustMarshalPayload(domain.LabelPayload{LabelSlug: l}),
			}
			if err := domain.ValidateEvent(labelEvt, meta); err != nil {
				return nil, fmt.Errorf("validation: %w", err)
			}
			if err := w.SignEvent(&labelEvt); err != nil {
				return nil, fmt.Errorf("signing: %w", err)
			}
			if err := w.Proj.DB.AppendEvents(ctx, []domain.Event{labelEvt}); err != nil {
				return nil, err
			}
		}

		events, err := w.Proj.DB.GetEventsForWorkItem(ctx, workItemID)
		if err != nil {
			return nil, err
		}
		ordered := domain.CausalOrder(events)
		wi, err := domain.Reduce(ordered)
		if err != nil {
			return nil, err
		}
		if err := w.Proj.DB.UpsertWorkItem(ctx, wi); err != nil {
			return nil, err
		}
		sharedID, err := w.Proj.DB.AllocateSharedID(ctx, workItemID, w.Proj.Config.ProjectKey)
		if err != nil {
			return nil, fmt.Errorf("allocating shared ID: %w", err)
		}
		wi.SharedID = sharedID
		w.Logger().InfoContext(ctx, "event appended",
			slog.String("type", string(domain.EventWorkCreated)),
			slog.String("work_item", string(workItemID)),
			slog.String("event_id", string(event.ID)),
			slog.String("actor_id", string(event.ActorID)),
			slog.String("shared_id", string(sharedID)),
		)
		return &CreateResult{WorkItem: wi, SharedID: sharedID}, nil
	})
}

// simpleEvent is a helper that builds a basic event with heads-as-parents and appends.
func (w *WorkOps) simpleEvent(ctx context.Context, id domain.WorkItemID, etype domain.EventType, payload any, withMeta bool) (*domain.WorkItem, error) {
	return locked(w, ctx, func(ctx context.Context) (*domain.WorkItem, error) {
		heads, _ := w.Proj.DB.GetHeads(ctx, id)
		evt := domain.Event{
			ID: domain.NewEventID(), WorkItemID: id, Type: etype,
			ParentEventIDs: heads, ActorID: w.Proj.Config.ActorID, Timestamp: time.Now().UTC(),
			Payload: domain.MustMarshalPayload(payload),
		}
		if withMeta {
			meta, err := w.LoadMeta(ctx)
			if err != nil {
				return nil, err
			}
			evt.MetaVersion = meta.Version
			if err := domain.ValidateEvent(evt, meta); err != nil {
				return nil, fmt.Errorf("validation: %w", err)
			}
		}
		return w.AppendAndMaterialize(ctx, id, evt)
	})
}

func (w *WorkOps) Comment(ctx context.Context, id domain.WorkItemID, body string) (*domain.WorkItem, error) {
	if body == "" {
		return nil, fmt.Errorf("body is required")
	}
	return w.simpleEvent(ctx, id, domain.EventWorkCommented, domain.CommentPayload{Body: body, ProducedBy: w.producedBy("")}, false)
}

// Close ends an item's lifecycle. Any kind can be closed, but if the kind's
// workflow has a closed status, its transitions apply.
func (w *WorkOps) Close(ctx context.Context, id domain.WorkItemID) (*domain.WorkItem, error) {
	return shared(w, ctx, func(ctx context.Context) (*domain.WorkItem, error) {
		return locked(w, ctx, func(ctx context.Context) (*domain.WorkItem, error) {
			wi, meta, err := w.itemAndMeta(ctx, id)
			if err != nil {
				return nil, err
			}
			if err := checkClosable(wi, meta); err != nil {
				return nil, err
			}
			wi, err = w.simpleEvent(ctx, id, domain.EventWorkClosed, domain.ClosedPayload{}, false)
			if err != nil {
				return nil, err
			}
			return w.releaseOwn(ctx, wi, "item closed")
		})
	})
}

// releaseOwn gives up this actor's lease once there is nothing left to hold it
// for.
func (w *WorkOps) releaseOwn(ctx context.Context, wi *domain.WorkItem, reason string) (*domain.WorkItem, error) {
	if wi.LeaseHolder == nil || *wi.LeaseHolder != w.ActorID() {
		return wi, nil
	}
	return w.LeaseRelease(ctx, wi.ID, reason)
}

// checkApprovals enforces the kind's review policy before an item is closed.
func checkApprovals(wi *domain.WorkItem, meta *domain.MetaConfig) error {
	required, have := meta.RequiredReviews(wi.Kind), wi.Approvals()
	if have >= required {
		return nil
	}
	return fmt.Errorf("cannot close: %d of %d required approvals; reviews before the latest changes, and by actors who worked on the item, don't count", have, required)
}

// Reopen returns an item to its kind's initial status, whatever the workflow's
// transitions say.
func (w *WorkOps) Reopen(ctx context.Context, id domain.WorkItemID) (*domain.WorkItem, error) {
	wi, meta, err := w.itemAndMeta(ctx, id)
	if err != nil {
		return nil, err
	}
	return w.simpleEvent(ctx, id, domain.EventWorkReopened,
		domain.ReopenedPayload{Status: meta.InitialStatus(wi.Kind)}, false)
}

func (w *WorkOps) SetStatus(ctx context.Context, id domain.WorkItemID, from, to string) (*domain.WorkItem, error) {
	return locked(w, ctx, func(ctx context.Context) (*domain.WorkItem, error) {
		wi, meta, err := w.itemAndMeta(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := meta.ValidateStatusChange(wi.Kind, wi.Status, to); err != nil {
			return nil, err
		}
		if to == domain.ClosedStatus {
			if err := checkApprovals(wi, meta); err != nil {
				return nil, err
			}
		}
		return w.simpleEvent(ctx, id, domain.EventWorkStatusSet, domain.StatusSetPayload{From: from, To: to}, true)
	})
}

func (w *WorkOps) itemAndMeta(ctx context.Context, id domain.WorkItemID) (*domain.WorkItem, *domain.MetaConfig, error) {
	wi, err := w.getWorkItem(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	meta, err := w.LoadMeta(ctx)
	return wi, meta, err
}

func (w *WorkOps) AddLabel(ctx context.Context, id domain.WorkItemID, slug string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkLabelAdded, domain.LabelPayload{LabelSlug: slug}, true)
}

func (w *WorkOps) RemoveLabel(ctx context.Context, id domain.WorkItemID, slug string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkLabelRemoved, domain.LabelPayload{LabelSlug: slug}, true)
}

func (w *WorkOps) Assign(ctx context.Context, id domain.WorkItemID, assignee domain.ActorID) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkAssigned, domain.AssignPayload{Assignee: assignee}, false)
}

func (w *WorkOps) Unassign(ctx context.Context, id domain.WorkItemID, assignee domain.ActorID) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkUnassigned, domain.AssignPayload{Assignee: assignee}, false)
}

func (w *WorkOps) Link(ctx context.Context, id domain.WorkItemID, relationType string, target domain.WorkItemID) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkLinked, domain.RelationPayload{RelationType: relationType, TargetWorkItem: target}, true)
}

func (w *WorkOps) Unlink(ctx context.Context, id domain.WorkItemID, relationType string, target domain.WorkItemID) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkUnlinked, domain.RelationPayload{RelationType: relationType, TargetWorkItem: target}, false)
}

// AttachResult carries the resulting work item plus allocated artifact metadata.
type AttachResult struct {
	WorkItem   *domain.WorkItem
	ArtifactID domain.ArtifactID
	Filename   string
	SizeBytes  int64
	Hash       string
}

// AttachOptions say more about a file. All can be empty.
type AttachOptions struct {
	Type string // one of the project's artifact types
	Role string // what it is for: one of domain.SemanticRoles
	Tool string // what made it
}

func (w *WorkOps) Attach(ctx context.Context, id domain.WorkItemID, filePath string, o AttachOptions) (*AttachResult, error) {
	if err := checkRole(o.Role); err != nil {
		return nil, err
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return nil, fmt.Errorf("file not found: %w", err)
	}
	if info.Size() > blob.MaxBlobSize {
		return nil, fmt.Errorf("file too large: %d bytes (max %d)", info.Size(), blob.MaxBlobSize)
	}
	hash, size, err := blob.ComputeFileHash(filePath)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := w.Proj.Blobs.Put(ctx, hash, f); err != nil {
		return nil, fmt.Errorf("storing blob: %w", err)
	}
	filename := filepath.Base(filePath)
	mimeType := mime.TypeByExtension(filepath.Ext(filename))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	artID := domain.NewArtifactID()
	wi, err := w.simpleEvent(ctx, id, domain.EventWorkArtifactAdded, domain.ArtifactAddedPayload{
		ArtifactID: artID, ContentHash: hash, Filename: filename, MimeType: mimeType, SizeBytes: size,
		ArtifactType: o.Type, SemanticRole: o.Role, ProducedBy: w.producedBy(o.Tool),
	}, true)
	if err != nil {
		return nil, err
	}
	return &AttachResult{WorkItem: wi, ArtifactID: artID, Filename: filename, SizeBytes: size, Hash: hash}, nil
}

// Download writes one of an item's artifacts to a local file. The artifact is
// given by ID or file name, and may be left out if there is only one. dest is
// a file, or a directory to use the artifact's own name in. An existing file is
// not overwritten.
func (w *WorkOps) Download(ctx context.Context, id domain.WorkItemID, ref, dest string) (string, error) {
	wi, err := w.Proj.DB.GetWorkItem(ctx, id)
	if err != nil {
		return "", err
	}
	if wi == nil {
		return "", fmt.Errorf("work item not found")
	}
	found, err := findArtifact(wi, ref)
	if err != nil {
		return "", err
	}

	if dest == "" {
		dest = "."
	}
	if info, err := os.Stat(dest); err == nil && info.IsDir() {
		// The name comes from whoever attached the file: never let it be a path.
		name := filepath.Base(filepath.Clean("/" + strings.ReplaceAll(found.Filename, `\`, "/")))
		if name == "/" || name == "." {
			name = string(found.ID)
		}
		dest = filepath.Join(dest, name)
	}
	src, err := w.Proj.Blobs.Get(ctx, found.ContentHash)
	if err != nil {
		return "", fmt.Errorf("the content of %s is not here; get it with a sync: %w", found.Filename, err)
	}
	defer src.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("%s already exists; choose another destination", dest)
	}
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, src); err != nil {
		out.Close()
		return "", err
	}
	return dest, out.Close()
}

func (w *WorkOps) Detach(ctx context.Context, id domain.WorkItemID, artID domain.ArtifactID) (*domain.WorkItem, error) {
	wi, err := w.Proj.DB.GetWorkItem(ctx, id)
	if err != nil {
		return nil, err
	}
	if wi == nil {
		return nil, fmt.Errorf("work item not found")
	}
	found := false
	for _, a := range wi.Artifacts {
		if a.ID == artID {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("artifact %s not found", artID)
	}
	return w.simpleEvent(ctx, id, domain.EventWorkArtifactRemoved, domain.ArtifactRemovedPayload{ArtifactID: artID}, false)
}

// LeaseResult carries lease metadata.
type LeaseResult struct {
	// Before is the item before it was leased, with any interrupted attempt.
	Before         *domain.WorkItem `json:"-"`
	WorkItem       *domain.WorkItem
	LeaseID        domain.LeaseID
	LeaseExpiresAt time.Time
	DurationSec    int
	// AttemptID is the attempt now running, "" if the item was completed before.
	AttemptID domain.AttemptID
}

// Lease claims an item. If the project has a server, the server decides, unless
// offline is set: then someone else may lease the item at the same time.
func (w *WorkOps) Lease(ctx context.Context, id domain.WorkItemID, offline bool) (*LeaseResult, error) {
	return w.lease(ctx, func(context.Context) (domain.WorkItemID, error) { return id, nil }, 5, offline)
}

// LeaseNext leases the item that the actor should do next, of one kind if kind
// is not "". Several that ask at once get different items. It is for work on
// one item at a time, so it refuses if the actor still holds another.
//
// If nothing is free, it tries again for as long as wait says, each time that the
// server tells of a change or, without that, every few seconds. It does not wait
// if there is nothing to wait for, as when all work is finished. If ctx ends
// while it waits, nobody is there to do the work, so it leaves nothing leased.
func (w *WorkOps) LeaseNext(ctx context.Context, kind string, offline bool, wait time.Duration) (*LeaseResult, error) {
	try := func(ctx context.Context) (*LeaseResult, error) {
		// Each time someone else gets there first, that is one item less to ask for.
		return w.lease(ctx, func(ctx context.Context) (domain.WorkItemID, error) { return w.next(ctx, kind) }, 100, offline)
	}
	res, err := try(ctx)
	if wait <= 0 || !errors.As(err, new(*NothingFreeError)) {
		return res, err
	}
	if w.OnWait != nil {
		w.OnWait(wait)
	}
	deadline := time.Now().Add(wait)
	watchCtx, stop := context.WithCancel(ctx)
	defer stop()
	watcher, failed := w.watch(watchCtx, offline), false
	for {
		if time.Until(deadline) <= 0 {
			return nil, err
		}
		if err := watcher.pause(ctx, deadline, failed); err != nil {
			return nil, err
		}
		// Once asked, the server may grant the lease: see it through, even if ctx
		// ends, to know what to give back.
		tryCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline.Add(refreshPatience))
		res, err = try(tryCtx)
		cancel()
		if ctx.Err() != nil {
			if err == nil {
				_, err = w.LeaseRelease(context.WithoutCancel(ctx), res.WorkItem.ID, "Nobody was waiting for it any more")
			}
			return nil, errors.Join(ctx.Err(), err)
		}
		// The server may be away for a moment: that is no reason to stop.
		failed = errors.As(err, new(*unreachableError))
		if !failed && !errors.As(err, new(*NothingFreeError)) {
			return res, err
		}
	}
}

// NothingFreeError means that there is unfinished work, but none to pick up now.
type NothingFreeError struct{ msg string }

func (e *NothingFreeError) Error() string { return e.msg }

// AllDoneError means that there is no unfinished work, so none to wait for.
type AllDoneError struct{ msg string }

func (e *AllDoneError) Error() string { return e.msg }

// picker chooses the item to lease.
type picker func(context.Context) (domain.WorkItemID, error)

// lease leases an item and begins an attempt at it. Agents would forget to begin
// one, and without it nobody sees that work was interrupted before a checkpoint.
func (w *WorkOps) lease(ctx context.Context, pick picker, tries int, offline bool) (res *LeaseResult, err error) {
	start := w.startHere
	if w.Proj.Config.ServerURL != "" && !offline {
		start = w.Start
		res, err = w.claim(ctx, pick, tries)
	} else {
		res, err = w.leaseHere(ctx, pick)
	}
	if err != nil || res.WorkItem.CompletedAttempt != nil { // leased to close it, say
		return res, err
	}
	// Not part of the claim: servers of earlier versions would refuse that.
	started, err := start(ctx, res.WorkItem.ID)
	if err != nil {
		// The lease stands. Checkpoint and complete begin an attempt if need be.
		w.Logger().WarnContext(ctx, "could not begin an attempt with the lease", slog.String("work_item_id", string(res.WorkItem.ID)), slog.Any("err", err))
		return res, nil
	}
	res.WorkItem, res.AttemptID = started.WorkItem, started.AttemptID
	return res, nil
}

// next chooses the item for LeaseNext, or says why there is none.
func (w *WorkOps) next(ctx context.Context, kind string) (domain.WorkItemID, error) {
	q, err := w.Queue(ctx)
	if err != nil {
		return "", err
	}
	var open []domain.WorkItem
	for _, wi := range q.Items() {
		if q.IsDone(&wi) {
			continue
		}
		if wi.LeaseHolder != nil {
			if *wi.LeaseHolder == w.ActorID() && wi.CompletedAttempt == nil {
				return "", fmt.Errorf("you still hold the lease on %s: finish it, or give it back with lease-release. If that was another agent in this folder, act under a name of your own: --as <name>, or %s", ItemRef(&wi), project.AgentEnv)
			}
		}
		if kind == "" || wi.Kind == kind {
			open = append(open, wi)
		}
	}
	if mine := q.ReadyFor(w.ActorID(), open); len(mine) > 0 {
		return mine[0].ID, nil
	}
	return "", NothingFree(q, open, kind)
}

// NothingFree says why there is nothing to pick up among the items of a kind,
// or of all kinds if that is "": all are done, or others have them, or they wait.
func NothingFree(q *domain.Queue, items []domain.WorkItem, kind string) error {
	var open []domain.WorkItem
	leased := 0
	for _, wi := range items {
		if q.IsDone(&wi) {
			continue
		}
		open = append(open, wi)
		if wi.LeaseHolder != nil {
			leased++
		}
	}
	of := ""
	if kind != "" {
		of = " of kind " + kind
	}
	if len(open) == 0 {
		return &AllDoneError{fmt.Sprintf("there is no unfinished work%s, so nothing to wait for", of)}
	}
	others := len(q.Ready(open))
	text := fmt.Sprintf("nothing%s is free now: %d leased, %d waiting for something", of, leased, len(open)-leased-others)
	if others > 0 {
		text += fmt.Sprintf(", %d meant for others", others)
	}
	return &NothingFreeError{text}
}

func (w *WorkOps) leaseHere(ctx context.Context, pick picker) (*LeaseResult, error) {
	return locked(w, ctx, func(ctx context.Context) (*LeaseResult, error) {
		id, err := pick(ctx)
		if err != nil {
			return nil, err
		}
		res, events, err := w.newLease(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, evt := range events {
			if res.WorkItem, err = w.AppendAndMaterialize(ctx, id, evt); err != nil {
				return nil, err
			}
		}
		return res, nil
	})
}

// newLease makes the events that lease an item, without storing them.
func (w *WorkOps) newLease(ctx context.Context, id domain.WorkItemID) (*LeaseResult, []domain.Event, error) {
	wi, err := w.Proj.DB.GetWorkItem(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if wi == nil {
		return nil, nil, fmt.Errorf("work item not found")
	}
	if wi.LeaseHolder != nil {
		return nil, nil, w.alreadyLeased(ctx, wi)
	}
	if wi.Status == domain.ClosedStatus {
		return nil, nil, fmt.Errorf("%s is closed: the work is done. Choose another item or, to have it redone, reopen it first", DisplayID(wi))
	}
	heads, err := w.Proj.DB.GetHeads(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now().UTC()
	var events []domain.Event
	add := func(etype domain.EventType, payload any) {
		evt := domain.Event{
			ID: domain.NewEventID(), WorkItemID: id, Type: etype,
			ParentEventIDs: heads, ActorID: w.ActorID(), Timestamp: now,
			Payload: domain.MustMarshalPayload(payload),
		}
		events = append(events, evt)
		heads = []domain.EventID{evt.ID}
	}
	// Taking over from someone whose lease ran out ends their attempt; your own
	// interrupted attempt stays, for you to carry on.
	if a := wi.Interrupted(); a != nil && a.ActorID != w.ActorID() {
		add(domain.EventWorkExecutionAbandoned, domain.ExecutionAbandonedPayload{
			AttemptID: a.AttemptID, Reason: "Interrupted: the lease ended and " + string(w.ActorID()) + " took over",
		})
	}
	durationSec := w.leasePolicy(ctx, wi.Kind).DefaultDurationSec
	res := &LeaseResult{Before: wi, LeaseID: domain.NewLeaseID(), DurationSec: durationSec, LeaseExpiresAt: now.Add(time.Duration(durationSec) * time.Second)}
	add(domain.EventWorkLeased, domain.LeasedPayload{
		LeaseID: res.LeaseID, LeaseDurationSec: durationSec, LeaseExpiresAt: res.LeaseExpiresAt, Generation: 1,
	})
	return res, events, nil
}

// leasePolicy returns the policy for a work kind, or the fallback for kinds
// without one. A zero maximum means no limit.
func (w *WorkOps) leasePolicy(ctx context.Context, kind string) domain.LeasePolicy {
	if meta, _ := w.LoadMeta(ctx); meta != nil {
		if p := meta.GetLeasePolicy(kind); p != nil {
			return *p
		}
	}
	return domain.LeasePolicy{DefaultDurationSec: domain.DefaultLeaseSec, MaxDurationSec: 3600}
}

// LeaseRenew extends the caller's active lease to durationSec from now, or by
// the kind's default duration if durationSec is 0. It never shortens a lease:
// if the current one already lasts longer, it is returned unchanged.
func (w *WorkOps) LeaseRenew(ctx context.Context, id domain.WorkItemID, durationSec int) (*LeaseResult, error) {
	return shared(w, ctx, func(ctx context.Context) (*LeaseResult, error) {
		return locked(w, ctx, func(ctx context.Context) (*LeaseResult, error) {
			wi, err := w.Proj.DB.GetWorkItem(ctx, id)
			if err != nil {
				return nil, err
			}
			if wi == nil {
				return nil, fmt.Errorf("work item not found")
			}
			if wi.LeaseHolder == nil || wi.LeaseID == nil || wi.LeaseExpiresAt == nil {
				return nil, fmt.Errorf("no active lease to renew (never leased, released, or expired); lease the item again")
			}
			if *wi.LeaseHolder != w.ActorID() {
				return nil, fmt.Errorf("cannot renew lease: held by %s", *wi.LeaseHolder)
			}

			policy := w.leasePolicy(ctx, wi.Kind)
			if durationSec == 0 {
				durationSec = policy.DefaultDurationSec
			}
			if durationSec < 0 {
				return nil, fmt.Errorf("lease duration must be positive")
			}
			if policy.MaxDurationSec > 0 && durationSec > policy.MaxDurationSec {
				return nil, fmt.Errorf("lease duration %ds exceeds the %ds maximum for kind %q", durationSec, policy.MaxDurationSec, wi.Kind)
			}

			expiresAt := time.Now().UTC().Add(time.Duration(durationSec) * time.Second)
			if !expiresAt.After(*wi.LeaseExpiresAt) {
				return &LeaseResult{
					WorkItem: wi, LeaseID: *wi.LeaseID, LeaseExpiresAt: *wi.LeaseExpiresAt,
					DurationSec: int(time.Until(*wi.LeaseExpiresAt).Seconds()),
				}, nil
			}

			// Acquiring a lease is generation 1 and each renewal adds one.
			if policy.MaxRenewals > 0 && wi.LeaseGeneration > uint64(policy.MaxRenewals) {
				return nil, fmt.Errorf("lease already renewed %d times, the maximum for kind %q; it expires at %s",
					policy.MaxRenewals, wi.Kind, wi.LeaseExpiresAt.Format(time.RFC3339))
			}

			leaseID := *wi.LeaseID
			newWI, err := w.simpleEvent(ctx, id, domain.EventWorkLeaseRenewed, domain.LeaseRenewedPayload{
				LeaseID: leaseID, LeaseExpiresAt: expiresAt, Generation: wi.LeaseGeneration + 1,
			}, false)
			if err != nil {
				return nil, err
			}
			return &LeaseResult{WorkItem: newWI, LeaseID: leaseID, LeaseExpiresAt: expiresAt, DurationSec: durationSec}, nil
		})
	})
}

// LeaseReleaseResult carries lease-hold metrics so callers can log how long
// every lease was held — useful for spotting stuck/abandoned leases.
type LeaseReleaseResult struct {
	WorkItem       *domain.WorkItem
	LeaseDurHeldMs int64
}

func (w *WorkOps) LeaseRelease(ctx context.Context, id domain.WorkItemID, reason string) (*domain.WorkItem, error) {
	res, err := w.LeaseReleaseDetailed(ctx, id, reason)
	if err != nil || res == nil {
		return nil, err
	}
	return res.WorkItem, nil
}

// LeaseReleaseDetailed releases the current lease and returns the held
// duration in ms. Logs an INFO line so the metric shows up in mcp.log
// alongside the corresponding event-appended record.
func (w *WorkOps) LeaseReleaseDetailed(ctx context.Context, id domain.WorkItemID, reason string) (*LeaseReleaseResult, error) {
	return shared(w, ctx, func(ctx context.Context) (*LeaseReleaseResult, error) {
		return locked(w, ctx, func(ctx context.Context) (*LeaseReleaseResult, error) {
			wi, err := w.Proj.DB.GetWorkItem(ctx, id)
			if err != nil {
				return nil, err
			}
			if wi == nil {
				return nil, fmt.Errorf("work item not found")
			}
			if wi.LeaseHolder == nil {
				return &LeaseReleaseResult{WorkItem: wi}, nil
			}

			// Recover the original acquisition timestamp by walking the event log
			// for the most recent lease event. This is the only place we time
			// individual lease holds; if it ever shows up on hot paths it's worth
			// caching the value on WorkItem during reduction.
			var heldMs int64
			if events, evErr := w.Proj.DB.GetEventsForWorkItem(ctx, id); evErr == nil {
				var latest time.Time
				for _, e := range events {
					if e.Type == domain.EventWorkLeased && e.Timestamp.After(latest) {
						latest = e.Timestamp
					}
				}
				if !latest.IsZero() {
					heldMs = time.Since(latest).Milliseconds()
				}
			}

			// An attempt with a checkpoint stays, for someone to carry on. Else
			// there is nothing to carry on from: the item was not worked on.
			if a := wi.Running(); a != nil && a.ActorID == w.ActorID() && (a.LastCheckpoint == nil || wi.Status == domain.ClosedStatus) {
				why := reason
				if why == "" {
					why = "Released without a checkpoint"
				}
				if _, err := w.simpleEvent(ctx, id, domain.EventWorkExecutionAbandoned, domain.ExecutionAbandonedPayload{AttemptID: a.AttemptID, Reason: why}, false); err != nil {
					return nil, err
				}
			}

			payload := domain.LeaseReleasedPayload{Reason: reason}
			if wi.LeaseID != nil {
				payload.LeaseID = *wi.LeaseID
			}
			newWI, err := w.simpleEvent(ctx, id, domain.EventWorkLeaseReleased, payload, false)
			if err != nil {
				return nil, err
			}
			w.Logger().InfoContext(ctx, "lease released",
				slog.String("work_item", string(id)),
				slog.Int64("lease_dur_held_ms", heldMs),
			)
			return &LeaseReleaseResult{WorkItem: newWI, LeaseDurHeldMs: heldMs}, nil
		})
	})
}

// StartResult carries the attempt ID.
type StartResult struct {
	WorkItem  *domain.WorkItem
	AttemptID domain.AttemptID
	Already   bool // the attempt was running before, usually since the lease
}

// Start begins another attempt at an item that the actor has leased, or returns
// the one that is running.
func (w *WorkOps) Start(ctx context.Context, id domain.WorkItemID) (*StartResult, error) {
	return shared(w, ctx, func(ctx context.Context) (*StartResult, error) { return w.startHere(ctx, id) })
}

func (w *WorkOps) startHere(ctx context.Context, id domain.WorkItemID) (*StartResult, error) {
	return locked(w, ctx, func(ctx context.Context) (*StartResult, error) {
		wi, err := w.getWorkItem(ctx, id)
		if err != nil {
			return nil, err
		}
		if wi.CurrentAttempt != nil && wi.LeaseHolder != nil && *wi.LeaseHolder == w.ActorID() {
			return &StartResult{WorkItem: wi, AttemptID: *wi.CurrentAttempt, Already: true}, nil
		}
		attemptID := domain.NewAttemptID()
		wi, err = w.simpleEvent(ctx, id, domain.EventWorkExecutionStarted,
			domain.ExecutionStartedPayload{AttemptID: attemptID}, false)
		if err != nil {
			return nil, err
		}
		return &StartResult{WorkItem: wi, AttemptID: attemptID}, nil
	})
}

// attempt returns the running attempt, beginning one if the last one failed, or
// if an earlier version of dits leased the item. That needs the lease.
func (w *WorkOps) attempt(ctx context.Context, wi *domain.WorkItem, action string) (domain.AttemptID, error) {
	if wi.CurrentAttempt != nil {
		return *wi.CurrentAttempt, nil
	}
	if wi.Status == domain.ClosedStatus {
		return "", fmt.Errorf("%s is closed: the work is done", DisplayID(wi))
	}
	if wi.LeaseHolder == nil {
		return "", fmt.Errorf("cannot %s: no active lease; lease the item first", action)
	}
	started, err := w.startHere(ctx, wi.ID)
	if err != nil {
		return "", err
	}
	return started.AttemptID, nil
}

// CompleteResult says whether completing an item also closed it.
type CompleteResult struct {
	WorkItem  *domain.WorkItem
	AttemptID domain.AttemptID
	// OpenBecause is why the item is not closed, or "" if it is.
	OpenBecause string
	// CanClose is whether Close would work now, once the result is accepted.
	CanClose bool
}

// Complete ends the attempt and closes the item, unless keepOpen is set or
// something else has to happen first, such as an approval.
func (w *WorkOps) Complete(ctx context.Context, id domain.WorkItemID, summary string, keepOpen bool) (*CompleteResult, error) {
	_, err := w.keepTurn(ctx, id)
	if err != nil {
		return nil, err
	}
	return shared(w, ctx, func(ctx context.Context) (*CompleteResult, error) {
		return locked(w, ctx, func(ctx context.Context) (*CompleteResult, error) {
			wi, meta, err := w.itemAndMeta(ctx, id)
			if err != nil {
				return nil, err
			}
			if err := w.checkTurn(ctx, wi); err != nil {
				return nil, err
			}
			attemptID, err := w.attempt(ctx, wi, "complete")
			if err != nil {
				return nil, err
			}
			wi, err = w.simpleEvent(ctx, id, domain.EventWorkExecutionCompleted,
				domain.ExecutionCompletedPayload{AttemptID: attemptID, Summary: summary}, false)
			if err != nil {
				return nil, err
			}
			res := &CompleteResult{AttemptID: attemptID, OpenBecause: whyNotClose(wi, meta, keepOpen), CanClose: checkClosable(wi, meta) == nil}
			if res.OpenBecause == "" && wi.Status != domain.ClosedStatus {
				if wi, err = w.Close(ctx, id); err != nil {
					return nil, fmt.Errorf("the attempt is completed, but the item could not be closed: %w", err)
				}
			}
			res.WorkItem, err = w.releaseOwn(ctx, wi, "attempt completed")
			return res, err
		})
	})
}

// whyNotClose says why completed work must not be closed yet, or "".
func whyNotClose(wi *domain.WorkItem, meta *domain.MetaConfig, keepOpen bool) string {
	if keepOpen {
		return "you asked to keep it open"
	}
	if required := meta.RequiredReviews(wi.Kind); wi.Approvals() < required {
		return "its kind needs approval"
	}
	for _, r := range wi.Reviews {
		if r.Verdict == "" {
			return "a review was requested and has no verdict yet"
		}
	}
	for _, e := range wi.Evals {
		if e.Verdict == "" {
			return "an eval was requested and has no verdict yet"
		}
	}
	if err := checkClosable(wi, meta); err != nil {
		return err.Error() + "; give it another status first"
	}
	return ""
}

// checkClosable checks the kind's review policy and workflow.
func checkClosable(wi *domain.WorkItem, meta *domain.MetaConfig) error {
	if err := checkApprovals(wi, meta); err != nil {
		return err
	}
	if wf := meta.GetWorkflowForKind(wi.Kind); wf != nil && wf.HasStatus(domain.ClosedStatus) {
		return meta.ValidateStatusChange(wi.Kind, wi.Status, domain.ClosedStatus)
	}
	return nil
}

// judge records a verdict on an item's work. If that sends completed work back,
// the item is reopened if it was closed: otherwise nobody would redo it.
func (w *WorkOps) judge(ctx context.Context, id domain.WorkItemID, etype domain.EventType, payload any) (*domain.WorkItem, error) {
	return locked(w, ctx, func(ctx context.Context) (*domain.WorkItem, error) {
		before, err := w.getWorkItem(ctx, id)
		if err != nil {
			return nil, err
		}
		wi, err := w.simpleEvent(ctx, id, etype, payload, false)
		if err != nil {
			return nil, err
		}
		if before.Status == domain.ClosedStatus && before.CompletedAttempt != nil && wi.CompletedAttempt == nil {
			return w.Reopen(ctx, id)
		}
		return wi, nil
	})
}

func (w *WorkOps) Fail(ctx context.Context, id domain.WorkItemID, errMsg string, retryable bool) (*domain.WorkItem, error) {
	_, err := w.keepTurn(ctx, id)
	if err != nil {
		return nil, err
	}
	return shared(w, ctx, func(ctx context.Context) (*domain.WorkItem, error) {
		return locked(w, ctx, func(ctx context.Context) (*domain.WorkItem, error) {
			wi, err := w.getWorkItem(ctx, id)
			if err != nil {
				return nil, err
			}
			if err := w.checkTurn(ctx, wi); err != nil {
				return nil, err
			}
			if wi.CurrentAttempt == nil {
				// Not begun here: a repeated fail would then count as another failure.
				return nil, fmt.Errorf("no attempt is running, so none can fail; if the last one ended and you tried again, start one first")
			}
			return w.simpleEvent(ctx, id, domain.EventWorkExecutionFailed,
				domain.ExecutionFailedPayload{AttemptID: *wi.CurrentAttempt, Error: errMsg, Retryable: retryable}, false)
		})
	})
}

// Checkpoint records progress and renews the lease, so that work which keeps
// checkpointing keeps its lease. The checkpoint stands even if the lease can't
// be renewed, but not if someone else has the item by now.
func (w *WorkOps) Checkpoint(ctx context.Context, id domain.WorkItemID, summary string, progress float64) (*domain.WorkItem, error) {
	again, err := w.keepTurn(ctx, id)
	if err != nil {
		return nil, err
	}
	return shared(w, ctx, func(ctx context.Context) (*domain.WorkItem, error) {
		return locked(w, ctx, func(ctx context.Context) (*domain.WorkItem, error) {
			if err := checkFraction("progress", progress); err != nil {
				return nil, err
			}
			wi, err := w.getWorkItem(ctx, id)
			if err != nil {
				return nil, err
			}
			if err := w.checkTurn(ctx, wi); err != nil {
				return nil, err
			}
			attemptID, err := w.attempt(ctx, wi, "checkpoint")
			if err != nil {
				return nil, err
			}
			wi, err = w.simpleEvent(ctx, id, domain.EventWorkCheckpointed,
				domain.CheckpointedPayload{AttemptID: attemptID, Summary: summary, Progress: progress}, false)
			if err != nil {
				return nil, err
			}

			if again {
				w.notify("Your lease on %s had run out. Nobody had taken the item, so you have it again.", DisplayID(wi))
			}

			// Where renewals are limited, frequent checkpoints must not use them all up
			// at once: wait until half the default duration has passed.
			policy := w.leasePolicy(ctx, wi.Kind)
			if policy.MaxRenewals > 0 && wi.LeaseExpiresAt != nil &&
				time.Until(*wi.LeaseExpiresAt) > time.Duration(policy.DefaultDurationSec)*time.Second/2 {
				return wi, nil
			}
			renewed, err := w.LeaseRenew(ctx, id, 0)
			if err != nil {
				w.Logger().WarnContext(ctx, "checkpoint did not renew the lease",
					slog.String("work_item_id", string(id)), slog.Any("err", err))
				if wi.LeaseExpiresAt == nil || time.Now().After(*wi.LeaseExpiresAt) {
					return w.getWorkItem(ctx, id) // without the lease that has run out
				}
				return wi, nil
			}
			return renewed.WorkItem, nil
		})
	})
}

func (w *WorkOps) Block(ctx context.Context, id domain.WorkItemID, reason string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkBlocked, domain.BlockedPayload{Reason: reason}, false)
}

func (w *WorkOps) Unblock(ctx context.Context, id domain.WorkItemID, reason string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkUnblocked, domain.UnblockedPayload{Reason: reason}, false)
}

func (w *WorkOps) Observe(ctx context.Context, id domain.WorkItemID, summary string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkObservationRecorded, domain.ObservationRecordedPayload{Summary: summary, ProducedBy: w.producedBy("")}, false)
}

func checkFraction(what string, v float64) error {
	if v >= 0 && v <= 1 {
		return nil
	}
	return fmt.Errorf("%s must be from 0 to 1, e.g. 0.8 for 80%%", what)
}

func (w *WorkOps) Plan(ctx context.Context, id domain.WorkItemID, summary, plan string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkPlanProposed, domain.PlanProposedPayload{Plan: plan, Summary: summary, ProducedBy: w.producedBy("")}, false)
}

// HandoffResult carries the allocated handoff ID.
type HandoffResult struct {
	WorkItem  *domain.WorkItem
	HandoffID domain.HandoffID
}

func (w *WorkOps) Handoff(ctx context.Context, id domain.WorkItemID, to domain.ActorID, contextText string) (*HandoffResult, error) {
	handoffID := domain.NewHandoffID()
	wi, err := w.simpleEvent(ctx, id, domain.EventWorkHandedOff,
		domain.HandedOffPayload{HandoffID: handoffID, From: w.Proj.Config.ActorID, To: to, Context: contextText}, false)
	if err != nil {
		return nil, err
	}
	return &HandoffResult{WorkItem: wi, HandoffID: handoffID}, nil
}

// ReviewResult carries the allocated review ID.
type ReviewResult struct {
	WorkItem *domain.WorkItem
	ReviewID domain.ReviewID
}

func (w *WorkOps) Review(ctx context.Context, id domain.WorkItemID, scope string) (*ReviewResult, error) {
	reviewID := domain.NewReviewID()
	wi, err := w.simpleEvent(ctx, id, domain.EventWorkReviewRequested,
		domain.ReviewRequestedPayload{ReviewID: reviewID, Scope: scope}, false)
	if err != nil {
		return nil, err
	}
	return &ReviewResult{WorkItem: wi, ReviewID: reviewID}, nil
}

// EvalResult says which eval was requested or completed.
type EvalResult struct {
	WorkItem *domain.WorkItem
	EvalID   domain.EvalID
}

func (w *WorkOps) EvalRequest(ctx context.Context, id domain.WorkItemID, scope, subjectKind, subjectRef, rubricRef string) (*EvalResult, error) {
	evalID := domain.NewEvalID()
	wi, err := w.simpleEvent(ctx, id, domain.EventWorkEvalRequested,
		domain.EvalRequestedPayload{
			EvalID: evalID, SubjectKind: subjectKind, SubjectRef: subjectRef,
			RubricRef: rubricRef, Scope: scope,
		}, false)
	if err != nil {
		return nil, err
	}
	return &EvalResult{WorkItem: wi, EvalID: evalID}, nil
}

// EvalComplete records the verdict of a requested eval. evalID may be empty if
// exactly one is pending. What is left out of the subject and the rubric is as
// in the request.
func (w *WorkOps) EvalComplete(ctx context.Context, id domain.WorkItemID, evalID, subjectKind, subjectRef, rubricRef, verdict, summary string, metrics json.RawMessage) (*EvalResult, error) {
	if verdict == "" {
		return nil, fmt.Errorf("a verdict is needed: pass, fail or partial")
	}
	wi, err := w.getWorkItem(ctx, id)
	if err != nil {
		return nil, err
	}
	evalID, err = pickPending("eval", evalID, wi.Evals, func(e domain.Eval) (string, bool) {
		return string(e.EvalID), e.Verdict == ""
	})
	if err != nil {
		return nil, err
	}
	for _, e := range wi.Evals {
		if string(e.EvalID) != evalID {
			continue
		}
		if subjectKind == "" && subjectRef == "" {
			subjectKind, subjectRef = e.SubjectKind, e.SubjectRef
		}
		rubricRef = cmp.Or(rubricRef, e.RubricRef)
	}
	wi, err = w.judge(ctx, id, domain.EventWorkEvalCompleted,
		domain.EvalCompletedPayload{
			EvalID:      domain.EvalID(evalID),
			SubjectKind: subjectKind,
			SubjectRef:  subjectRef,
			RubricRef:   rubricRef,
			Verdict:     verdict,
			Summary:     summary,
			Metrics:     metrics,
			ProducedBy:  w.producedBy(""),
		})
	if err != nil {
		return nil, err
	}
	return &EvalResult{WorkItem: wi, EvalID: domain.EvalID(evalID)}, nil
}

func (w *WorkOps) Retain(ctx context.Context, id domain.WorkItemID, subjectKind, subjectRef, reason, evalRef string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkOutcomeRetained,
		domain.OutcomeRetainedPayload{
			SubjectKind: subjectKind, SubjectRef: subjectRef,
			Reason: reason, EvalRef: evalRef,
		}, false)
}

func (w *WorkOps) Discard(ctx context.Context, id domain.WorkItemID, subjectKind, subjectRef, reason string) (*domain.WorkItem, error) {
	return w.judge(ctx, id, domain.EventWorkOutcomeDiscarded,
		domain.OutcomeDiscardedPayload{
			SubjectKind: subjectKind, SubjectRef: subjectRef, Reason: reason,
		})
}

// ---------- Decisions on plans, handoffs and reviews ----------

// pickPending returns ref if given, or else the ID of the only pending entry.
func pickPending[T any](what, ref string, items []T, pending func(T) (id string, ok bool)) (string, error) {
	if ref != "" {
		return ref, nil
	}
	var ids []string
	for _, it := range items {
		if id, ok := pending(it); ok {
			ids = append(ids, id)
		}
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("no pending %s", what)
	case 1:
		return ids[0], nil
	}
	return "", fmt.Errorf("%d pending %ss; specify one of: %s", len(ids), what, strings.Join(ids, ", "))
}

func (w *WorkOps) getWorkItem(ctx context.Context, id domain.WorkItemID) (*domain.WorkItem, error) {
	wi, err := w.Proj.DB.GetWorkItem(ctx, id)
	if err == nil && wi == nil {
		err = fmt.Errorf("work item not found")
	}
	return wi, err
}

// DecidePlan accepts or rejects a proposed plan. planID may be empty if exactly
// one plan is pending. A rejection needs a comment giving the reason.
func (w *WorkOps) DecidePlan(ctx context.Context, id domain.WorkItemID, planID domain.EventID, accept bool, comment string) (*domain.WorkItem, error) {
	wi, err := w.getWorkItem(ctx, id)
	if err != nil {
		return nil, err
	}
	ref, err := pickPending("plan", string(planID), wi.Plans, func(p domain.Plan) (string, bool) {
		return string(p.EventID), p.Status == domain.DecisionPending
	})
	if err != nil {
		return nil, err
	}
	if accept {
		return w.simpleEvent(ctx, id, domain.EventWorkPlanAccepted,
			domain.PlanAcceptedPayload{PlanEventID: domain.EventID(ref), Comment: comment}, false)
	}
	if comment == "" {
		return nil, fmt.Errorf("a reason is required to reject a plan")
	}
	return w.simpleEvent(ctx, id, domain.EventWorkPlanRejected,
		domain.PlanRejectedPayload{PlanEventID: domain.EventID(ref), Reason: comment}, false)
}

// DecideHandoff accepts or rejects a handoff addressed to the current actor.
// handoffID may be empty if exactly one such handoff is pending.
func (w *WorkOps) DecideHandoff(ctx context.Context, id domain.WorkItemID, handoffID domain.HandoffID, accept bool, comment string) (*domain.WorkItem, error) {
	wi, err := w.getWorkItem(ctx, id)
	if err != nil {
		return nil, err
	}
	ref, err := pickPending("handoff to you", string(handoffID), wi.Handoffs, func(h domain.Handoff) (string, bool) {
		return string(h.ID), h.Status == domain.DecisionPending && h.To == w.ActorID()
	})
	if err != nil {
		return nil, err
	}
	if accept {
		return w.simpleEvent(ctx, id, domain.EventWorkHandoffAccepted,
			domain.HandoffAcceptedPayload{HandoffID: domain.HandoffID(ref), Comment: comment}, false)
	}
	if comment == "" {
		return nil, fmt.Errorf("a reason is required to reject a handoff")
	}
	return w.simpleEvent(ctx, id, domain.EventWorkHandoffRejected,
		domain.HandoffRejectedPayload{HandoffID: domain.HandoffID(ref), Reason: comment}, false)
}

// ReviewComplete records a verdict on a requested review. reviewID may be empty
// if exactly one review is pending.
func (w *WorkOps) ReviewComplete(ctx context.Context, id domain.WorkItemID, reviewID domain.ReviewID, verdict, comment string) (*domain.WorkItem, error) {
	switch verdict {
	case domain.VerdictApprove, domain.VerdictRequestChanges, domain.VerdictReject:
	default:
		return nil, fmt.Errorf("unknown verdict %q: use approve, request_changes or reject", verdict)
	}
	wi, err := w.getWorkItem(ctx, id)
	if err != nil {
		return nil, err
	}
	ref, err := pickPending("review", string(reviewID), wi.Reviews, func(r domain.Review) (string, bool) {
		return string(r.ID), r.Verdict == ""
	})
	if err != nil {
		return nil, err
	}
	return w.judge(ctx, id, domain.EventWorkReviewCompleted,
		domain.ReviewCompletedPayload{ReviewID: domain.ReviewID(ref), Verdict: verdict, Comment: comment})
}

func (w *WorkOps) alreadyLeased(ctx context.Context, wi *domain.WorkItem) error {
	until := wi.LeaseExpiresAt.Local().Format(time.RFC3339)
	if *wi.LeaseHolder == w.ActorID() {
		return fmt.Errorf("you already hold the lease, until %s. If that was another agent in this folder, leave the item to it, and act under a name of your own: --as <name>, or %s", until, project.AgentEnv)
	}
	holder := string(*wi.LeaseHolder)
	if who, err := w.People(ctx); err == nil {
		holder = who.Show(*wi.LeaseHolder)
	}
	return fmt.Errorf("already leased by %s until %s; choose another item", holder, until)
}

// explainNotHolder names both actors: they may be the same agent, which did not
// say who it is every time.
func (w *WorkOps) explainNotHolder(ctx context.Context, e *domain.NotHolderError) error {
	who, err := w.People(ctx)
	if err != nil {
		return e
	}
	me := who.NameOf(e.Actor)
	if me == "" {
		me = string(e.Actor)
	}
	return fmt.Errorf("%s: %s holds the lease, and you act as %s. If you leased it, act under the same name again: --as <name>, or %s", e.Action, who.Show(e.Holder), me, project.AgentEnv)
}
