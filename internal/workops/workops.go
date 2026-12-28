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
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lenulus/pf/internal/blob"
	"github.com/lenulus/pf/internal/crypto"
	"github.com/lenulus/pf/internal/domain"
	"github.com/lenulus/pf/internal/logging"
	"github.com/lenulus/pf/internal/project"
	"github.com/lenulus/pf/internal/store"
	dsync "github.com/lenulus/pf/internal/sync"
)

// WorkOps wraps an open project and exposes high-level work-item operations.
// Callers are responsible for closing the underlying project (Close()).
type WorkOps struct {
	Proj   *project.Project
	logger *slog.Logger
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

// Open locates the project from cwd (same discovery rules as the CLI) and
// opens it. Callers must defer w.Close().
func Open() (*WorkOps, error) {
	root, err := project.FindRoot()
	if err != nil {
		return nil, err
	}
	p, err := project.Load(root)
	if err != nil {
		return nil, err
	}
	return &WorkOps{Proj: p}, nil
}

// OpenAt opens the project rooted at the given .dits parent directory.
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

// SignEvent signs the event in place if the project has a private key.
func (w *WorkOps) SignEvent(e *domain.Event) error {
	if k := w.Proj.PrivKey(); k != nil {
		return crypto.SignEvent(e, k)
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
}

// SubmitSignedEvent appends an externally-signed event. Unlike
// AppendAndMaterialize it does NOT (re-)sign: the event arrives already signed
// by some actor's custodial key, and this path VERIFIES that signature against
// the actor's registered public key before admitting it. This is the
// per-user/custodial-signing entry point (plan §8.2 / Track F.1): the appended
// event stays attributed to whoever signed it rather than the project actor.
//
// It rejects on: a missing signature, an unknown/keyless actor, an invalid
// signature, or a protocol-validation failure. On success it appends, re-reduces,
// and returns the updated WorkItem — mirroring AppendAndMaterialize's tail.
func (w *WorkOps) SubmitSignedEvent(ctx context.Context, event domain.Event) (*domain.WorkItem, error) {
	log := w.Logger()
	if len(event.Signature) == 0 {
		return nil, fmt.Errorf("submitted event has no signature")
	}
	if event.WorkItemID == "" {
		return nil, fmt.Errorf("submitted event has no work_item_id")
	}
	if event.ActorID == "" {
		return nil, fmt.Errorf("submitted event has no actor_id")
	}

	// Verify the signature against the actor's REGISTERED public key. An actor
	// with no registered key cannot submit pre-signed events through this path
	// (they must actor_register first).
	pubKeyHex, err := w.Proj.DB.GetActorPublicKey(ctx, event.ActorID)
	if err != nil {
		return nil, fmt.Errorf("looking up public key for %s: %w", event.ActorID, err)
	}
	if pubKeyHex == "" {
		return nil, fmt.Errorf("unknown actor %s: no registered public key", event.ActorID)
	}
	pubKey, err := crypto.ParsePublicKey(pubKeyHex)
	if err != nil {
		return nil, fmt.Errorf("malformed public key for %s: %w", event.ActorID, err)
	}
	valid, err := crypto.VerifyEvent(&event, pubKey)
	if err != nil {
		return nil, fmt.Errorf("verifying signature for event %s: %w", event.ID, err)
	}
	if !valid {
		log.ErrorContext(ctx, "submitted event rejected: invalid signature",
			slog.String("type", string(event.Type)),
			slog.String("work_item", string(event.WorkItemID)),
			slog.String("event_id", string(event.ID)),
			slog.String("actor_id", string(event.ActorID)),
		)
		return nil, fmt.Errorf("invalid signature on event %s from actor %s", event.ID, event.ActorID)
	}

	workItemID := event.WorkItemID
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
	err = domain.ValidateProtocolFull(event, existing, hasEvent)
	if err == nil {
		err = w.checkSubmitted(ctx, event, existing)
	}
	if err != nil {
		log.ErrorContext(ctx, "submitted event rejected",
			slog.String("type", string(event.Type)),
			slog.String("work_item", string(workItemID)),
			slog.String("event_id", string(event.ID)),
			slog.String("actor_id", string(event.ActorID)),
			slog.Any("err", err),
		)
		return nil, err
	}
	if err := w.Proj.DB.AppendEvents(ctx, []domain.Event{event}); err != nil {
		return nil, fmt.Errorf("appending event: %w", err)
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
	if existing != nil && existing.SharedID != "" {
		wi.SharedID = existing.SharedID
	}
	if err := w.Proj.DB.UpsertWorkItem(ctx, wi); err != nil {
		return nil, err
	}
	log.InfoContext(ctx, "signed event submitted",
		slog.String("type", string(event.Type)),
		slog.String("work_item", string(workItemID)),
		slog.String("event_id", string(event.ID)),
		slog.String("actor_id", string(event.ActorID)),
	)
	return wi, nil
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
}

// simpleEvent is a helper that builds a basic event with heads-as-parents and appends.
func (w *WorkOps) simpleEvent(ctx context.Context, id domain.WorkItemID, etype domain.EventType, payload any, withMeta bool) (*domain.WorkItem, error) {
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
}

func (w *WorkOps) Comment(ctx context.Context, id domain.WorkItemID, body string) (*domain.WorkItem, error) {
	if body == "" {
		return nil, fmt.Errorf("body is required")
	}
	return w.simpleEvent(ctx, id, domain.EventWorkCommented, domain.CommentPayload{Body: body}, false)
}

// Close ends an item's lifecycle. Any kind can be closed, but if the kind's
// workflow has a closed status, its transitions apply.
func (w *WorkOps) Close(ctx context.Context, id domain.WorkItemID) (*domain.WorkItem, error) {
	wi, meta, err := w.itemAndMeta(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := checkClose(wi, meta); err != nil {
		return nil, err
	}
	wi, err = w.simpleEvent(ctx, id, domain.EventWorkClosed, domain.ClosedPayload{}, false)
	if err != nil {
		return nil, err
	}
	return w.releaseOwn(ctx, wi, "item closed")
}

// releaseOwn gives up this actor's lease once there is nothing left to hold it
// for.
func (w *WorkOps) releaseOwn(ctx context.Context, wi *domain.WorkItem, reason string) (*domain.WorkItem, error) {
	if wi.LeaseHolder == nil || *wi.LeaseHolder != w.ActorID() {
		return wi, nil
	}
	return w.LeaseRelease(ctx, wi.ID, reason)
}

func checkClose(wi *domain.WorkItem, meta *domain.MetaConfig) error {
	if err := checkApprovals(wi, meta); err != nil {
		return err
	}
	if wf := meta.GetWorkflowForKind(wi.Kind); wf != nil && wf.HasStatus(domain.ClosedStatus) {
		return meta.ValidateStatusChange(wi.Kind, wi.Status, domain.ClosedStatus)
	}
	return nil
}

func checkStatusSet(wi *domain.WorkItem, meta *domain.MetaConfig, to string) error {
	if err := meta.ValidateStatusChange(wi.Kind, wi.Status, to); err != nil {
		return err
	}
	if to == domain.ClosedStatus {
		return checkApprovals(wi, meta)
	}
	return nil
}

// checkSubmitted applies the workflow and review rules to an event that didn't
// come through Close or SetStatus.
func (w *WorkOps) checkSubmitted(ctx context.Context, e domain.Event, wi *domain.WorkItem) error {
	if wi == nil || (e.Type != domain.EventWorkClosed && e.Type != domain.EventWorkStatusSet) {
		return nil
	}
	meta, err := w.LoadMeta(ctx)
	if err != nil {
		return err
	}
	if e.Type == domain.EventWorkClosed {
		return checkClose(wi, meta)
	}
	var p domain.StatusSetPayload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return fmt.Errorf("invalid status_set payload: %w", err)
	}
	return checkStatusSet(wi, meta, p.To)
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
	wi, meta, err := w.itemAndMeta(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := checkStatusSet(wi, meta, to); err != nil {
		return nil, err
	}
	return w.simpleEvent(ctx, id, domain.EventWorkStatusSet, domain.StatusSetPayload{From: from, To: to}, true)
}

// SetTitle renames a work item (work.title_set).
func (w *WorkOps) SetTitle(ctx context.Context, id domain.WorkItemID, title string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkTitleSet, domain.TitleSetPayload{Title: title}, false)
}

// SetBody sets a work item's body/summary text (work.body_set).
func (w *WorkOps) SetBody(ctx context.Context, id domain.WorkItemID, body string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkBodySet, domain.BodySetPayload{Body: body}, false)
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

// FieldSet writes a single opaque scalar projection field (latest write per key
// wins). Methodology-agnostic: DITS attaches no meaning to field or value.
func (w *WorkOps) FieldSet(ctx context.Context, id domain.WorkItemID, field, value string) (*domain.WorkItem, error) {
	if field == "" {
		return nil, fmt.Errorf("field is required")
	}
	return w.simpleEvent(ctx, id, domain.EventWorkFieldSet, domain.FieldSetPayload{Field: field, Value: value}, false)
}

// ScheduleSet replaces a work item's staged timeline wholesale (latest write
// wins). Methodology-agnostic: stage keys/states/precisions are opaque to DITS.
func (w *WorkOps) ScheduleSet(ctx context.Context, id domain.WorkItemID, stages []domain.ScheduleStage) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkScheduleSet, domain.ScheduleSetPayload{Stages: stages}, false)
}

// Classify places a work item within a taxonomy node. withMeta=true so the
// taxonomy/node references are validated against the current meta.
func (w *WorkOps) Classify(ctx context.Context, id domain.WorkItemID, taxonomySlug, nodeSlug string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkClassified, domain.ClassificationPayload{TaxonomySlug: taxonomySlug, NodeSlug: nodeSlug}, true)
}

func (w *WorkOps) Declassify(ctx context.Context, id domain.WorkItemID, taxonomySlug, nodeSlug string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkDeclassified, domain.ClassificationPayload{TaxonomySlug: taxonomySlug, NodeSlug: nodeSlug}, true)
}

// BindRole binds an actor to a named role on a work item.
func (w *WorkOps) BindRole(ctx context.Context, id domain.WorkItemID, roleSlug string, actor domain.ActorID) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkRoleBound, domain.RoleBindingPayload{RoleSlug: roleSlug, Actor: actor}, true)
}

func (w *WorkOps) UnbindRole(ctx context.Context, id domain.WorkItemID, roleSlug string, actor domain.ActorID) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkRoleUnbound, domain.RoleBindingPayload{RoleSlug: roleSlug, Actor: actor}, true)
}

// ---------- ACK lifecycle ----------

// AckFile files a commitment for bilateral acceptance, allocating an AckID.
func (w *WorkOps) AckFile(ctx context.Context, id domain.WorkItemID, scopeSummary, deliveryTiming, targetOutcome, acceptanceCriteria string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkAckFiled, domain.AckFiledPayload{
		AckID:              domain.NewAckID(),
		ScopeSummary:       scopeSummary,
		DeliveryTiming:     deliveryTiming,
		TargetOutcome:      targetOutcome,
		AcceptanceCriteria: acceptanceCriteria,
	}, true)
}

// AckAccept records that one side (specifier|builder) stands behind the
// current commitment.
func (w *WorkOps) AckAccept(ctx context.Context, id domain.WorkItemID, who, note string) (*domain.WorkItem, error) {
	if err := w.requireAck(ctx, id); err != nil {
		return nil, err
	}
	return w.simpleEvent(ctx, id, domain.EventWorkAckAccepted, domain.AckSidePayload{Who: who, Note: note}, true)
}

// AckReject records that one side rejects the current commitment.
func (w *WorkOps) AckReject(ctx context.Context, id domain.WorkItemID, who, note string) (*domain.WorkItem, error) {
	if err := w.requireAck(ctx, id); err != nil {
		return nil, err
	}
	return w.simpleEvent(ctx, id, domain.EventWorkAckRejected, domain.AckSidePayload{Who: who, Note: note}, true)
}

// AckClear puts one side (specifier|builder), or both, back to pending.
func (w *WorkOps) AckClear(ctx context.Context, id domain.WorkItemID, who, reason string) (*domain.WorkItem, error) {
	if err := w.requireAck(ctx, id); err != nil {
		return nil, err
	}
	return w.simpleEvent(ctx, id, domain.EventWorkAckCleared, domain.AckClearedPayload{Who: who, Reason: reason}, true)
}

// requireAck fails if no commitment has been filed. Without one, the reducer
// ignores the event, so the caller would be told of a change that never happened.
func (w *WorkOps) requireAck(ctx context.Context, id domain.WorkItemID) error {
	wi, _, err := w.itemAndMeta(ctx, id)
	if err != nil {
		return err
	}
	if len(wi.Acks) == 0 {
		return fmt.Errorf("no commitment has been filed yet: file its scope before accepting, rejecting or changing it")
	}
	return nil
}

// AckAmend amends the current commitment. Per the ACK lifecycle: if the
// amendment is material (scope/timeline/target change) and either side has
// already accepted, an ack_cleared(both) is auto-emitted, resetting both sides
// to pending. A target_change additionally emits review_requested (the
// reviewer target is left to meta/methodology — Pilot routes it to Leadership).
// A clarification never clears. All side effects are normal signed events.
func (w *WorkOps) AckAmend(ctx context.Context, id domain.WorkItemID, amendmentType string, fields []string, reason string) (*domain.WorkItem, error) {
	if !domain.IsValidAmendmentType(amendmentType) {
		return nil, fmt.Errorf("invalid amendment type %q", amendmentType)
	}
	if err := w.requireAck(ctx, id); err != nil {
		return nil, err
	}
	wi, err := w.simpleEvent(ctx, id, domain.EventWorkAckAmended, domain.AckAmendedPayload{
		AmendmentType: amendmentType, Fields: fields, Reason: reason,
	}, true)
	if err != nil {
		return nil, err
	}

	// Auto-clear both sides when a material amendment lands after acceptance.
	if domain.IsMaterialAmendment(amendmentType) && ackHasAcceptance(wi) {
		wi, err = w.simpleEvent(ctx, id, domain.EventWorkAckCleared, domain.AckClearedPayload{
			Who: domain.AckSideBoth, Reason: "material_amendment",
		}, true)
		if err != nil {
			return nil, err
		}
	}

	// A target change additionally requests review.
	if amendmentType == domain.AmendmentTargetChange {
		wi, err = w.simpleEvent(ctx, id, domain.EventWorkReviewRequested, domain.ReviewRequestedPayload{
			ReviewID: domain.NewReviewID(), Scope: "ack_target_change",
		}, false)
		if err != nil {
			return nil, err
		}
	}
	return wi, nil
}

// ackHasAcceptance reports whether the most recently filed ACK has either side
// in the accepted state.
func ackHasAcceptance(wi *domain.WorkItem) bool {
	if wi == nil || len(wi.Acks) == 0 {
		return false
	}
	a := wi.Acks[len(wi.Acks)-1]
	return a.Specifier == domain.AckAccepted || a.Builder == domain.AckAccepted
}

// AttachResult carries the resulting work item plus allocated artifact metadata.
type AttachResult struct {
	WorkItem   *domain.WorkItem
	ArtifactID domain.ArtifactID
	Filename   string
	SizeBytes  int64
	Hash       string
}

func (w *WorkOps) Attach(ctx context.Context, id domain.WorkItemID, filePath string) (*AttachResult, error) {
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
	}, false)
	if err != nil {
		return nil, err
	}
	return &AttachResult{WorkItem: wi, ArtifactID: artID, Filename: filename, SizeBytes: size, Hash: hash}, nil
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
	WorkItem       *domain.WorkItem
	LeaseID        domain.LeaseID
	LeaseExpiresAt time.Time
	DurationSec    int
}

func (w *WorkOps) Lease(ctx context.Context, id domain.WorkItemID) (*LeaseResult, error) {
	wi, err := w.Proj.DB.GetWorkItem(ctx, id)
	if err != nil {
		return nil, err
	}
	if wi == nil {
		return nil, fmt.Errorf("work item not found")
	}
	if wi.LeaseHolder != nil {
		return nil, fmt.Errorf("work item is already leased by %s", *wi.LeaseHolder)
	}
	durationSec := w.leasePolicy(ctx, wi.Kind).DefaultDurationSec
	now := time.Now().UTC()
	expiresAt := now.Add(time.Duration(durationSec) * time.Second)
	leaseID := domain.NewLeaseID()
	heads, _ := w.Proj.DB.GetHeads(ctx, id)
	evt := domain.Event{
		ID: domain.NewEventID(), WorkItemID: id, Type: domain.EventWorkLeased,
		ParentEventIDs: heads, ActorID: w.Proj.Config.ActorID, Timestamp: now,
		Payload: domain.MustMarshalPayload(domain.LeasedPayload{
			LeaseID: leaseID, LeaseDurationSec: durationSec,
			LeaseExpiresAt: expiresAt, Generation: 1,
		}),
	}
	newWI, err := w.AppendAndMaterialize(ctx, id, evt)
	if err != nil {
		return nil, err
	}
	return &LeaseResult{WorkItem: newWI, LeaseID: leaseID, LeaseExpiresAt: expiresAt, DurationSec: durationSec}, nil
}

// leasePolicy returns the policy for a work kind, or the fallback for kinds
// without one. A zero maximum means no limit.
func (w *WorkOps) leasePolicy(ctx context.Context, kind string) domain.LeasePolicy {
	if meta, _ := w.LoadMeta(ctx); meta != nil {
		if p := meta.GetLeasePolicy(kind); p != nil {
			return *p
		}
	}
	return domain.LeasePolicy{DefaultDurationSec: 300, MaxDurationSec: 3600}
}

// LeaseRenew extends the caller's active lease to durationSec from now, or by
// the kind's default duration if durationSec is 0. It never shortens a lease:
// if the current one already lasts longer, it is returned unchanged.
func (w *WorkOps) LeaseRenew(ctx context.Context, id domain.WorkItemID, durationSec int) (*LeaseResult, error) {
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
}

// StartResult carries the new attempt ID.
type StartResult struct {
	WorkItem  *domain.WorkItem
	AttemptID domain.AttemptID
}

func (w *WorkOps) Start(ctx context.Context, id domain.WorkItemID) (*StartResult, error) {
	attemptID := domain.NewAttemptID()
	wi, err := w.simpleEvent(ctx, id, domain.EventWorkExecutionStarted,
		domain.ExecutionStartedPayload{AttemptID: attemptID}, false)
	if err != nil {
		return nil, err
	}
	return &StartResult{WorkItem: wi, AttemptID: attemptID}, nil
}

func (w *WorkOps) Complete(ctx context.Context, id domain.WorkItemID, summary string) (*domain.WorkItem, error) {
	wi, err := w.Proj.DB.GetWorkItem(ctx, id)
	if err != nil {
		return nil, err
	}
	if wi == nil || wi.CurrentAttempt == nil {
		return nil, fmt.Errorf("no active attempt; start one first")
	}
	wi, err = w.simpleEvent(ctx, id, domain.EventWorkExecutionCompleted,
		domain.ExecutionCompletedPayload{AttemptID: *wi.CurrentAttempt, Summary: summary}, false)
	if err != nil {
		return nil, err
	}
	return w.releaseOwn(ctx, wi, "attempt completed")
}

func (w *WorkOps) Fail(ctx context.Context, id domain.WorkItemID, errMsg string, retryable bool) (*domain.WorkItem, error) {
	wi, err := w.Proj.DB.GetWorkItem(ctx, id)
	if err != nil {
		return nil, err
	}
	if wi == nil || wi.CurrentAttempt == nil {
		return nil, fmt.Errorf("no active attempt; start one first")
	}
	return w.simpleEvent(ctx, id, domain.EventWorkExecutionFailed,
		domain.ExecutionFailedPayload{AttemptID: *wi.CurrentAttempt, Error: errMsg, Retryable: retryable}, false)
}

// Checkpoint records progress and renews the lease, so that work which keeps
// checkpointing keeps its lease. The checkpoint stands even if the lease can't
// be renewed.
func (w *WorkOps) Checkpoint(ctx context.Context, id domain.WorkItemID, summary string, progress float64) (*domain.WorkItem, error) {
	if err := checkFraction("progress", progress); err != nil {
		return nil, err
	}
	wi, err := w.Proj.DB.GetWorkItem(ctx, id)
	if err != nil {
		return nil, err
	}
	if wi == nil || wi.CurrentAttempt == nil {
		return nil, fmt.Errorf("no active attempt; start one first")
	}
	wi, err = w.simpleEvent(ctx, id, domain.EventWorkCheckpointed,
		domain.CheckpointedPayload{AttemptID: *wi.CurrentAttempt, Summary: summary, Progress: progress}, false)
	if err != nil {
		return nil, err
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
		return wi, nil
	}
	return renewed.WorkItem, nil
}

func (w *WorkOps) Block(ctx context.Context, id domain.WorkItemID, reason string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkBlocked, domain.BlockedPayload{Reason: reason}, false)
}

func (w *WorkOps) Unblock(ctx context.Context, id domain.WorkItemID, reason string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkUnblocked, domain.UnblockedPayload{Reason: reason}, false)
}

func (w *WorkOps) Observe(ctx context.Context, id domain.WorkItemID, summary string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkObservationRecorded, domain.ObservationRecordedPayload{Summary: summary}, false)
}

// ObserveData records an observation carrying an opaque structured Data blob
// alongside the summary. DITS attaches no meaning to Data — a methodology uses
// it for a typed discriminator (e.g. RE's {entry_type:"status"|"risk"|"next"}).
func (w *WorkOps) ObserveData(ctx context.Context, id domain.WorkItemID, summary string, data json.RawMessage) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkObservationRecorded, domain.ObservationRecordedPayload{Summary: summary, Data: data}, false)
}

func checkFraction(what string, v float64) error {
	if v >= 0 && v <= 1 {
		return nil
	}
	return fmt.Errorf("%s must be from 0 to 1, e.g. 0.8 for 80%%", what)
}

func (w *WorkOps) Finding(ctx context.Context, id domain.WorkItemID, statement string, confidence float64) (*domain.WorkItem, error) {
	if err := checkFraction("confidence", confidence); err != nil {
		return nil, err
	}
	return w.simpleEvent(ctx, id, domain.EventWorkFindingRecorded,
		domain.FindingRecordedPayload{Statement: statement, Confidence: confidence}, false)
}

func (w *WorkOps) Plan(ctx context.Context, id domain.WorkItemID, summary, plan string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkPlanProposed, domain.PlanProposedPayload{Plan: plan, Summary: summary}, false)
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

// ReviewRequest emits a work.review_requested targeting a reviewer *role*
// (e.g. "leadership") rather than a concrete actor. The methodology routes the
// review to whoever holds that role. reviewerRole is required; scope is a
// free-form reason (e.g. "decision_idle"). DITS attaches no meaning to either —
// they ride the generic review payload.
func (w *WorkOps) ReviewRequest(ctx context.Context, id domain.WorkItemID, reviewerRole, scope string) (*ReviewResult, error) {
	if reviewerRole == "" {
		return nil, fmt.Errorf("reviewer_role is required")
	}
	reviewID := domain.NewReviewID()
	wi, err := w.simpleEvent(ctx, id, domain.EventWorkReviewRequested,
		domain.ReviewRequestedPayload{ReviewID: reviewID, ReviewerRole: reviewerRole, Scope: scope}, false)
	if err != nil {
		return nil, err
	}
	return &ReviewResult{WorkItem: wi, ReviewID: reviewID}, nil
}

// EvalRequestResult carries the allocated eval ID.
type EvalRequestResult struct {
	WorkItem *domain.WorkItem
	EvalID   domain.EvalID
}

func (w *WorkOps) EvalRequest(ctx context.Context, id domain.WorkItemID, scope, subjectKind, subjectRef, rubricRef string) (*EvalRequestResult, error) {
	evalID := domain.NewEvalID()
	wi, err := w.simpleEvent(ctx, id, domain.EventWorkEvalRequested,
		domain.EvalRequestedPayload{
			EvalID: evalID, SubjectKind: subjectKind, SubjectRef: subjectRef,
			RubricRef: rubricRef, Scope: scope,
		}, false)
	if err != nil {
		return nil, err
	}
	return &EvalRequestResult{WorkItem: wi, EvalID: evalID}, nil
}

func (w *WorkOps) EvalComplete(ctx context.Context, id domain.WorkItemID, evalID, subjectKind, subjectRef, rubricRef, verdict, summary string, metrics json.RawMessage) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkEvalCompleted,
		domain.EvalCompletedPayload{
			EvalID:      domain.EvalID(evalID),
			SubjectKind: subjectKind,
			SubjectRef:  subjectRef,
			RubricRef:   rubricRef,
			Verdict:     verdict,
			Summary:     summary,
			Metrics:     metrics,
		}, false)
}

func (w *WorkOps) Retain(ctx context.Context, id domain.WorkItemID, subjectKind, subjectRef, reason, evalRef string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkOutcomeRetained,
		domain.OutcomeRetainedPayload{
			SubjectKind: subjectKind, SubjectRef: subjectRef,
			Reason: reason, EvalRef: evalRef,
		}, false)
}

func (w *WorkOps) Discard(ctx context.Context, id domain.WorkItemID, subjectKind, subjectRef, reason string) (*domain.WorkItem, error) {
	return w.simpleEvent(ctx, id, domain.EventWorkOutcomeDiscarded,
		domain.OutcomeDiscardedPayload{
			SubjectKind: subjectKind, SubjectRef: subjectRef, Reason: reason,
		}, false)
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
	return w.simpleEvent(ctx, id, domain.EventWorkReviewCompleted,
		domain.ReviewCompletedPayload{ReviewID: domain.ReviewID(ref), Verdict: verdict, Comment: comment}, false)
}

// RegisterActor records an actor's public key. A registered key can't be
// replaced; see dsync.Engine.RegisterActor.
func (w *WorkOps) RegisterActor(ctx context.Context, actorID domain.ActorID, publicKey string, nodeID domain.NodeID) error {
	return dsync.NewEngineWithLogger(w.Proj.DB, w.Logger()).RegisterActor(ctx, actorID, publicKey, nodeID)
}
