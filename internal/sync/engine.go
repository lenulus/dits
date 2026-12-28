package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"sort"

	"github.com/lenulus/dits/internal/crypto"
	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/store"
)

// SignatureMode controls how the engine handles event signatures during sync.
const (
	SignatureModeWarn   = "warn"   // log warnings, accept events
	SignatureModeReject = "reject" // reject events whose signature is missing or can't be verified (default of dits-server)
	SignatureModeIgnore = "ignore" // skip signature verification entirely
)

// Engine handles sync logic for both server and client sides.
type Engine struct {
	db            store.DB
	logger        *slog.Logger
	signatureMode string
	admins        []domain.ActorID // who may change the project's settings
	acceptForged  bool             // see AcceptForged
}

func NewEngine(db store.DB) *Engine {
	return &Engine{db: db, logger: slog.Default(), signatureMode: SignatureModeWarn}
}

func NewEngineWithLogger(db store.DB, logger *slog.Logger) *Engine {
	return &Engine{db: db, logger: logger, signatureMode: SignatureModeWarn}
}

// SetSignatureMode configures how a server treats signatures: "warn", "reject", or "ignore".
func (e *Engine) SetSignatureMode(mode string) {
	e.signatureMode = mode
}

// atomically runs f with an engine that stores either everything or nothing.
func (e *Engine) atomically(ctx context.Context, f func(*Engine) error) error {
	return e.db.InTx(ctx, func(db store.DB) error {
		in := *e
		in.db = db
		return f(&in)
	})
}

// HandleSync processes a sync request (server-side). If it fails, it stores
// nothing.
func (e *Engine) HandleSync(ctx context.Context, req SyncRequest) (resp *SyncResponse, err error) {
	err = e.atomically(ctx, func(e *Engine) error {
		resp, err = e.handleSync(ctx, req)
		return err
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (e *Engine) handleSync(ctx context.Context, req SyncRequest) (*SyncResponse, error) {
	meta, err := e.checkProject(ctx, req.ProjectKey)
	if err != nil {
		return nil, err
	}

	before, ok, err := e.complete(ctx, &req)
	if err != nil {
		return nil, err
	}
	if !ok {
		heads, err := e.db.GetAllHeads(ctx)
		return &SyncResponse{Forgotten: true, Heads: heads}, err
	}

	// 0. Register actor if public key provided.
	if req.ActorID != "" && req.PublicKey != "" {
		if err := e.registerActor(ctx, req); err != nil {
			if e.signatureMode == SignatureModeReject {
				return nil, fmt.Errorf("registering actor: %w", err)
			}
			e.logger.Warn("failed to register actor", "actor_id", req.ActorID, "error", err)
		}
	}

	namesBefore, err := e.db.GetActorNames(ctx)
	if err != nil {
		return nil, err
	}
	if err := e.saveNames(ctx, req.Names); err != nil {
		return nil, err
	}
	if err := e.registerNamed(ctx, req); err != nil {
		return nil, err
	}
	if err := e.registerKeys(ctx, req.Keys, req.NodeID); err != nil {
		return nil, err
	}

	// Clients can send what is already here. A second copy must change nothing.
	if req.Events, err = e.unknownEvents(ctx, req.Events); err != nil {
		return nil, err
	}

	// 0b. Verify signatures on pushed events.
	if len(req.Events) > 0 && e.signatureMode != SignatureModeIgnore {
		if err := e.verifyEventSignatures(ctx, req.Events); err != nil {
			return nil, err
		}
	}

	// 0c. Advisory protocol validation on pushed events (log, don't reject).
	if len(req.Events) > 0 {
		e.advisoryProtocolValidation(ctx, req.Events)
	}

	// 1. Ingest client events.
	if len(req.Events) > 0 {
		if err := e.db.AppendEvents(ctx, req.Events); err != nil {
			return nil, fmt.Errorf("ingesting events: %w", err)
		}
	}

	// 1b. Accept newer settings from an admin.
	metaBefore := meta.Version
	meta, metaRefused, err := e.updateMeta(ctx, meta, req)
	if err != nil {
		return nil, err
	}

	// 2. Rematerialize, then assign shared IDs to new work items in creation
	// order, so a client's first sync to an empty server keeps its numbering.
	affectedWorkItems, err := e.db.GetAffectedWorkItemIDs(ctx, req.Events)
	if err != nil {
		return nil, err
	}

	var unnumbered []*domain.WorkItem
	for _, wiID := range affectedWorkItems {
		if err := e.rematerialize(ctx, wiID); err != nil {
			return nil, fmt.Errorf("rematerializing %s: %w", wiID, err)
		}

		wi, err := e.db.GetWorkItem(ctx, wiID)
		if err != nil {
			return nil, err
		}
		if wi != nil && wi.SharedID == "" {
			unnumbered = append(unnumbered, wi)
		}
	}
	if len(unnumbered) > 0 {
		sort.Slice(unnumbered, func(i, j int) bool {
			a, b := unnumbered[i], unnumbered[j]
			if !a.CreatedAt.Equal(b.CreatedAt) {
				return a.CreatedAt.Before(b.CreatedAt)
			}
			return a.ID < b.ID
		})
		for _, wi := range unnumbered {
			if _, err := e.db.AllocateSharedID(ctx, wi.ID, meta.ProjectKey); err != nil {
				return nil, fmt.Errorf("allocating shared ID: %w", err)
			}
		}
	}

	// 3. Compute events the client needs.
	serverHeads, err := e.db.GetAllHeads(ctx)
	if err != nil {
		return nil, err
	}

	missingEvents, err := e.findMissingEvents(ctx, serverHeads, req.Heads)
	if err != nil {
		return nil, fmt.Errorf("finding missing events: %w", err)
	}

	// 4. The client may need any shared ID, not just new ones, if one of its own
	// is wrong or missing. shortenResponse takes out those it has.
	sharedIDs, err := e.db.GetSharedIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading shared IDs: %w", err)
	}

	// 5. Store the client's heads as remote heads.
	newClientHeads := serverHeads

	resp := &SyncResponse{
		Events:    missingEvents,
		SharedIDs: sharedIDs,
		Heads:     serverHeads,
	}
	if resp.Names, err = e.db.GetActorNames(ctx); err != nil {
		return nil, fmt.Errorf("loading names: %w", err)
	}
	if resp.Keys, err = e.keysFor(ctx, missingEvents); err != nil {
		return nil, fmt.Errorf("loading keys: %w", err)
	}

	resp.Changed = len(req.Events) > 0 || meta.Version != metaBefore || !reflect.DeepEqual(resp.Names, namesBefore)

	resp.MetaRefused = metaRefused
	// At the same version, two changes made apart from each other can differ:
	// then the server's stands.
	if req.MetaVersion < meta.Version || req.MetaVersion == meta.Version && req.Meta != nil && !sameMeta(req.Meta, meta) {
		resp.Meta = meta
	}

	if err := e.db.SetRemoteHeads(ctx, req.NodeID, newClientHeads); err != nil {
		return nil, err
	}
	shortenResponse(resp, req, before)
	return resp, nil
}

// ErrWrongProject means that client and server are for different projects.
var ErrWrongProject = errors.New("wrong project")

// checkProject returns the server's settings if the request is for its project.
func (e *Engine) checkProject(ctx context.Context, key string) (*domain.MetaConfig, error) {
	meta, err := e.db.GetCurrentMeta(ctx)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, errors.New("this server has no project settings")
	}
	if key != meta.ProjectKey {
		return nil, fmt.Errorf("%w: this server is for project %q, not %q", ErrWrongProject, meta.ProjectKey, key)
	}
	return meta, nil
}

// SetAdmins says whose changes to the project's settings to accept. An actor's
// ID is derived from its key, so nobody else can sign as that actor.
func (e *Engine) SetAdmins(ids []domain.ActorID) { e.admins = ids }

// updateMeta stores the client's settings if they are newer and an admin signed
// them. It returns the settings that then hold, and why newer ones were refused.
func (e *Engine) updateMeta(ctx context.Context, current *domain.MetaConfig, req SyncRequest) (*domain.MetaConfig, string, error) {
	if req.MetaVersion <= current.Version && (req.Meta == nil || req.Meta.Version <= current.Version) {
		return current, "", nil
	}
	refuse := func(why string) (*domain.MetaConfig, string, error) {
		e.logger.WarnContext(ctx, "refused new project settings", "actor_id", req.ActorID, "reason", why)
		return current, why, nil
	}
	signed := req.SignedMeta
	if signed == nil {
		return refuse("they are not signed; this needs a newer version of dits")
	}
	actor, err := crypto.VerifyMeta(signed.Data, signed.PublicKey, signed.Signature)
	if err != nil {
		return refuse(err.Error())
	}
	if !slices.Contains(e.admins, actor) {
		return refuse(fmt.Sprintf("you are not an admin of this server; whoever runs it can start it with --admin %s", actor))
	}
	var next domain.MetaConfig
	if err := json.Unmarshal(signed.Data, &next); err != nil {
		return refuse("they cannot be read")
	}
	if next.ProjectKey != current.ProjectKey {
		return refuse(fmt.Sprintf("they are for project %q", next.ProjectKey))
	}
	if next.Version <= current.Version {
		return current, "", nil
	}
	if err := e.db.SaveMeta(ctx, &next); err != nil {
		return nil, "", fmt.Errorf("saving client meta: %w", err)
	}
	e.logger.InfoContext(ctx, "new project settings", "actor_id", actor, "version", next.Version)
	return &next, "", nil
}

func sameMeta(a, b *domain.MetaConfig) bool {
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}

// SignMeta makes a request carry its settings in a form the server accepts, if
// they are not those that every project starts with.
func (r *SyncRequest) SignMeta(id *crypto.Identity) error {
	if r.Meta == nil || r.Meta.Version <= domain.DefaultMetaConfig("").Version {
		return nil
	}
	data, err := json.Marshal(r.Meta)
	if err != nil {
		return err
	}
	sig, err := id.SignMeta(data)
	if err != nil {
		return err
	}
	r.SignedMeta = &SignedMeta{Data: data, PublicKey: id.PublicKey, Signature: sig}
	return nil
}

// ApplySync processes a sync response (client-side).
func (e *Engine) ApplySync(ctx context.Context, resp *SyncResponse, serverNodeID domain.NodeID) error {
	_, err := e.ApplySyncWithChanges(ctx, resp, serverNodeID)
	return err
}

// Applied tells what a sync response changed here.
type Applied struct {
	SharedIDs  []store.SharedIDChange // set or replaced
	Unverified int                    // new events without a signature that could be checked
}

// ErrForged means that an event is not signed by the actor it names.
var ErrForged = errors.New("invalid signature")

// AcceptForged makes ApplySync take events with an invalid signature too.
func (e *Engine) AcceptForged() { e.acceptForged = true }

// ApplySyncWithChanges is ApplySync, also reporting what changed. If it fails,
// it stores nothing.
func (e *Engine) ApplySyncWithChanges(ctx context.Context, resp *SyncResponse, serverNodeID domain.NodeID) (applied *Applied, err error) {
	err = e.atomically(ctx, func(e *Engine) error {
		applied, err = e.applySync(ctx, resp, serverNodeID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return applied, nil
}

// checkPulled counts events that cannot be verified. The server may hold some,
// for example from before events were signed. But a signature that is there and
// wrong means that someone changed the event, or wrote it in another's name.
func (e *Engine) checkPulled(ctx context.Context, events []domain.Event) (unverified int, err error) {
	project, err := e.projectKey(ctx)
	if err != nil {
		return 0, err
	}
	for i := range events {
		evt := &events[i]
		err := e.verifyEventSignature(ctx, project, evt)
		if err == nil {
			continue
		}
		unverified++
		e.logger.DebugContext(ctx, "signature not verified", "event_id", evt.ID, "actor_id", evt.ActorID, "error", err)
		if errors.Is(err, ErrForged) && !e.acceptForged {
			return 0, fmt.Errorf("the server sent event %s in the name of %s: %w", evt.ID, evt.ActorID, err)
		}
	}
	return unverified, nil
}

func (e *Engine) applySync(ctx context.Context, resp *SyncResponse, serverNodeID domain.NodeID) (*Applied, error) {
	// 1. Ingest server events that are new and genuine.
	if err := e.saveNames(ctx, resp.Names); err != nil {
		return nil, err
	}
	if err := e.registerNamed(ctx, SyncRequest{Names: resp.Names}); err != nil {
		return nil, err
	}
	if err := e.registerKeys(ctx, resp.Keys, ""); err != nil {
		return nil, err
	}
	fresh, err := e.unknownEvents(ctx, resp.Events)
	if err != nil {
		return nil, err
	}
	unverified, err := e.checkPulled(ctx, fresh)
	if err != nil {
		return nil, err
	}
	if len(fresh) > 0 {
		if err := e.db.AppendEvents(ctx, fresh); err != nil {
			return nil, fmt.Errorf("ingesting server events: %w", err)
		}
	}

	// 2. Rematerialize affected work items.
	affectedWorkItems, err := e.db.GetAffectedWorkItemIDs(ctx, resp.Events)
	if err != nil {
		return nil, err
	}
	for _, wiID := range affectedWorkItems {
		if err := e.rematerialize(ctx, wiID); err != nil {
			return nil, fmt.Errorf("rematerializing %s: %w", wiID, err)
		}
	}

	// 3. Adopt the server's shared IDs. Local ones are provisional until synced.
	changes, err := e.db.ApplySharedIDs(ctx, resp.SharedIDs)
	if err != nil {
		return nil, fmt.Errorf("applying shared IDs: %w", err)
	}

	// 4. Update meta if server sent a newer version.
	if resp.Meta != nil {
		localMeta, err := e.db.GetCurrentMeta(ctx)
		if err != nil {
			return nil, err
		}
		localVersion := domain.MetaVersion(0)
		if localMeta != nil {
			localVersion = localMeta.Version
			if resp.Meta.ProjectKey != localMeta.ProjectKey {
				return nil, fmt.Errorf("%w: the server sent settings for %q", ErrWrongProject, resp.Meta.ProjectKey)
			}
		}
		if resp.Meta.Version >= localVersion {
			if err := e.db.SaveMeta(ctx, resp.Meta); err != nil {
				return nil, fmt.Errorf("saving meta: %w", err)
			}
		}
	}

	// 5. Store server heads.
	if err := e.remember(ctx, serverNodeID, resp); err != nil {
		return nil, err
	}

	return &Applied{SharedIDs: changes, Unverified: unverified}, nil
}

// BuildSyncRequest creates a sync request to send to the server.
func (e *Engine) BuildSyncRequest(ctx context.Context, nodeID domain.NodeID, projectKey string, serverNodeID domain.NodeID) (*SyncRequest, error) {
	localHeads, err := e.db.GetAllHeads(ctx)
	if err != nil {
		return nil, err
	}

	remoteHeads, err := e.db.GetRemoteHeads(ctx, serverNodeID)
	if err != nil {
		return nil, err
	}

	eventsToPush, err := e.findMissingEvents(ctx, localHeads, remoteHeads)
	if err != nil {
		return nil, err
	}

	meta, err := e.db.GetCurrentMeta(ctx)
	if err != nil {
		return nil, err
	}
	var metaVersion domain.MetaVersion
	if meta != nil {
		metaVersion = meta.Version
	}

	names, err := e.db.GetActorNames(ctx)
	if err != nil {
		return nil, err
	}

	keys, err := e.keysFor(ctx, eventsToPush)
	if err != nil {
		return nil, err
	}

	req := &SyncRequest{
		Keys:        keys,
		Names:       names,
		NodeID:      nodeID,
		ProjectKey:  projectKey,
		Heads:       localHeads,
		Events:      eventsToPush,
		MetaVersion: metaVersion,
		Meta:        meta,
	}
	return req, e.shorten(ctx, req, serverNodeID, remoteHeads)
}

// findMissingEvents returns the events up to fromHeads that someone who has
// knownHeads, and so all that came before those, lacks. Parents come first.
func (e *Engine) findMissingEvents(ctx context.Context, fromHeads, knownHeads []domain.EventID) ([]domain.Event, error) {
	known := make(map[domain.EventID]bool, len(knownHeads))
	for _, h := range knownHeads {
		known[h] = true
	}
	var items []domain.WorkItemID // with something new, in order
	from := make(map[domain.WorkItemID][]domain.EventID)
	for _, h := range fromHeads {
		if known[h] {
			continue
		}
		event, err := e.db.GetEvent(ctx, h)
		if err != nil {
			return nil, fmt.Errorf("getting event %s: %w", h, err)
		}
		if event == nil {
			continue
		}
		if from[event.WorkItemID] == nil {
			items = append(items, event.WorkItemID)
		}
		from[event.WorkItemID] = append(from[event.WorkItemID], h)
	}

	var result []domain.Event
	for _, id := range items {
		events, err := e.db.GetEventsForWorkItem(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("getting events of %s: %w", id, err)
		}
		byID := make(map[domain.EventID]*domain.Event, len(events))
		var have []domain.EventID
		for i := range events {
			byID[events[i].ID] = &events[i]
			if known[events[i].ID] {
				have = append(have, events[i].ID)
			}
		}
		// walk marks the events and all that came before them, as far as they
		// are not in without.
		walk := func(ids []domain.EventID, without map[domain.EventID]bool) map[domain.EventID]bool {
			seen := make(map[domain.EventID]bool)
			for len(ids) > 0 {
				id := ids[len(ids)-1]
				ids = ids[:len(ids)-1]
				if evt := byID[id]; evt != nil && !seen[id] && !without[id] {
					seen[id] = true
					ids = append(ids, evt.ParentEventIDs...)
				}
			}
			return seen
		}
		missing := walk(from[id], walk(have, nil))
		for _, evt := range domain.CausalOrder(events) {
			if missing[evt.ID] {
				result = append(result, evt)
			}
		}
	}
	return result, nil
}

// rematerialize re-reduces all events for a work item and upserts the result.
func (e *Engine) rematerialize(ctx context.Context, workItemID domain.WorkItemID) error {
	events, err := e.db.GetEventsForWorkItem(ctx, workItemID)
	if err != nil {
		return err
	}
	if len(events) == 0 {
		return nil
	}

	if err := domain.CheckAcyclic(events); err != nil {
		return err
	}
	wi, err := domain.Reduce(domain.CausalOrder(events))
	if err != nil {
		return err
	}

	// Preserve existing shared ID.
	existing, err := e.db.GetWorkItem(ctx, workItemID)
	if err != nil {
		return err
	}
	if existing != nil && existing.SharedID != "" {
		wi.SharedID = existing.SharedID
	}

	return e.db.UpsertWorkItem(ctx, wi)
}

// registerActor records the key an actor signs with. The first key registered
// for an actor stays: accepting another would let anyone who knows an actor ID
// sign as that actor. The exception is a registered key that the actor ID wasn't
// derived from, which gives way to the one it was, so that nobody can lock an
// actor out by registering first.
func (e *Engine) registerActor(ctx context.Context, req SyncRequest) error {
	registered, err := e.db.GetActorPublicKey(ctx, req.ActorID)
	if err != nil {
		return err
	}
	genuine := keyMatchesActor(req.PublicKey, req.ActorID)
	switch {
	case registered == req.PublicKey:
	case registered == "":
		if !genuine && e.signatureMode == SignatureModeReject {
			return fmt.Errorf("public key does not belong to actor %s", req.ActorID)
		}
	case genuine && !keyMatchesActor(registered, req.ActorID):
		e.logger.Warn("replacing a registered key that did not belong to the actor", "actor_id", req.ActorID)
	default:
		return fmt.Errorf("actor %s is already registered with a different public key", req.ActorID)
	}
	return e.db.RegisterActor(ctx, req.ActorID, req.PublicKey, req.NodeID)
}

// saveNames stores the names actors chose. Every side checks them, whatever its
// signature mode: work must not go to someone who only claims to be a colleague.
func (e *Engine) saveNames(ctx context.Context, names []domain.ActorName) error {
	for _, n := range names {
		if err := crypto.VerifyName(n); err != nil {
			e.logger.Warn("ignoring an actor's name", "actor_id", n.ActorID, "error", err)
			continue
		}
		if err := e.db.SaveActorName(ctx, n); err != nil {
			return fmt.Errorf("saving a name: %w", err)
		}
	}
	return nil
}

// registerNamed records the keys of actors with a name. A project can hold the
// work of several agents, but presents only its owner's key when it syncs.
func (e *Engine) registerNamed(ctx context.Context, req SyncRequest) error {
	for _, n := range req.Names {
		registered, err := e.db.GetActorPublicKey(ctx, n.ActorID)
		if err != nil {
			return err
		}
		if registered == n.PublicKey || crypto.VerifyName(n) != nil {
			continue
		}
		if err := e.registerActor(ctx, SyncRequest{ActorID: n.ActorID, PublicKey: n.PublicKey, NodeID: req.NodeID}); err != nil {
			e.logger.Warn("failed to register actor", "actor_id", n.ActorID, "error", err)
		}
	}
	return nil
}

// registerKeys records keys that belong to the actors they are said to.
func (e *Engine) registerKeys(ctx context.Context, keys map[domain.ActorID]string, node domain.NodeID) error {
	for id, key := range keys {
		registered, err := e.db.GetActorPublicKey(ctx, id)
		if err != nil {
			return err
		}
		if registered == key || !keyMatchesActor(key, id) {
			continue
		}
		if err := e.registerActor(ctx, SyncRequest{ActorID: id, PublicKey: key, NodeID: node}); err != nil {
			e.logger.WarnContext(ctx, "failed to register actor", "actor_id", id, "error", err)
		}
	}
	return nil
}

// keysFor returns the keys known here of the actors that events are by.
func (e *Engine) keysFor(ctx context.Context, events []domain.Event) (map[domain.ActorID]string, error) {
	keys := map[domain.ActorID]string{}
	for _, evt := range events {
		if _, done := keys[evt.ActorID]; done {
			continue
		}
		key, err := e.db.GetActorPublicKey(ctx, evt.ActorID)
		if err != nil {
			return nil, err
		}
		keys[evt.ActorID] = key
	}
	maps.DeleteFunc(keys, func(_ domain.ActorID, key string) bool { return key == "" })
	return keys, nil
}

// unknownEvents leaves out events that are stored here.
func (e *Engine) unknownEvents(ctx context.Context, events []domain.Event) ([]domain.Event, error) {
	var unknown []domain.Event
	for _, evt := range events {
		if has, err := e.db.HasEvent(ctx, evt.ID); err != nil {
			return nil, err
		} else if !has {
			unknown = append(unknown, evt)
		}
	}
	return unknown, nil
}

func keyMatchesActor(publicKey string, actorID domain.ActorID) bool {
	key, err := crypto.ParsePublicKey(publicKey)
	return err == nil && crypto.ActorIDForKey(key) == actorID
}

// verifyEventSignatures checks each event against its actor's registered key.
// In reject mode, the first event that can't be verified fails the sync, whatever
// the reason. In warn mode, problems are only logged.
func (e *Engine) verifyEventSignatures(ctx context.Context, events []domain.Event) error {
	project, err := e.projectKey(ctx)
	if err != nil {
		return err
	}
	for i := range events {
		evt := &events[i]
		err := e.verifyEventSignature(ctx, project, evt)
		if err == nil {
			e.logger.Debug("signature verified", "event_id", evt.ID)
			continue
		}
		if e.signatureMode == SignatureModeReject {
			return fmt.Errorf("rejected event %s from actor %s: %w", evt.ID, evt.ActorID, err)
		}
		// Unsigned events and unknown actors are normal in warn mode.
		level := slog.LevelWarn
		if errors.Is(err, errUnsigned) || errors.Is(err, errUnknownActor) {
			level = slog.LevelDebug
		}
		e.logger.Log(ctx, level, "signature not verified", "event_id", evt.ID, "actor_id", evt.ActorID, "error", err)
	}
	return nil
}

var (
	errUnsigned     = errors.New("no signature")
	errUnknownActor = errors.New("no public key registered; the actor must sync with this server first")
)

// projectKey returns the key of the project, which signatures cover.
func (e *Engine) projectKey(ctx context.Context) (string, error) {
	meta, err := e.db.GetCurrentMeta(ctx)
	if err != nil || meta == nil {
		return "", err
	}
	return meta.ProjectKey, nil
}

func (e *Engine) verifyEventSignature(ctx context.Context, project string, evt *domain.Event) error {
	if len(evt.Signature) == 0 {
		return errUnsigned
	}
	registered, err := e.db.GetActorPublicKey(ctx, evt.ActorID)
	if err != nil {
		return fmt.Errorf("looking up public key: %w", err)
	}
	if registered == "" {
		return errUnknownActor
	}
	key, err := crypto.ParsePublicKey(registered)
	if err != nil {
		return err
	}
	valid, err := crypto.VerifyEvent(evt, project, key)
	if err != nil {
		return err
	}
	if !valid {
		return ErrForged
	}
	return nil
}

// advisoryProtocolValidation checks pushed events against incrementally simulated
// work item state. Events are grouped by WorkItemID, sorted causally, and each
// event is validated against simulated state that includes prior events from
// the same batch. Violations are logged at WARN level but events are not rejected.
func (e *Engine) advisoryProtocolValidation(ctx context.Context, events []domain.Event) {
	// Group events by work item.
	byWI := make(map[domain.WorkItemID][]domain.Event)
	for _, evt := range events {
		byWI[evt.WorkItemID] = append(byWI[evt.WorkItemID], evt)
	}

	for wiID, wiEvents := range byWI {
		// Load pre-batch state (may be nil for new work items).
		wi, _ := e.db.GetWorkItem(ctx, wiID)

		// Sort events in causal order for accurate sequential validation.
		ordered := domain.CausalOrder(wiEvents)

		// Create a mutable copy for incremental simulation.
		var simWI domain.WorkItem
		if wi != nil {
			simWI = *wi
		} else {
			// Empty work item for new creations.
			simWI = domain.WorkItem{
				Labels: []string{}, Assignees: []domain.ActorID{},
				Comments: []domain.Comment{}, Artifacts: []domain.Artifact{},
				Relations: []domain.Relation{}, Checkpoints: []domain.Checkpoint{},
				Observations: []domain.Observation{}, Findings: []domain.Finding{},
				Attempts: []domain.ExecutionAttempt{}, Evals: []domain.Eval{},
				Outcomes: []domain.Outcome{},
			}
		}

		// Track seen events for reference integrity lookups.
		seenEvents := make(map[string]bool)

		// Seed with existing events from the DB for this work item.
		existingEvents, _ := e.db.GetEventsForWorkItem(ctx, wiID)
		for _, existing := range existingEvents {
			seenEvents[domain.EventLookupKey(existing.Type, string(existing.ID))] = true
			if refKey := extractSyncPayloadRefKey(existing); refKey != "" {
				seenEvents[refKey] = true
			}
		}

		hasEvent := func(key string) bool { return seenEvents[key] }

		for _, evt := range ordered {
			// Validate against current simulated state + seen events.
			if err := domain.ValidateProtocolFull(evt, &simWI, hasEvent); err != nil {
				e.logger.Warn("protocol violation (advisory)",
					"event_id", evt.ID,
					"event_type", evt.Type,
					"work_item_id", evt.WorkItemID,
					"actor_id", evt.ActorID,
					"violation", err.Error(),
				)
			}

			// Apply event to simulated state for next iteration.
			domain.ApplyEvent(&simWI, evt)

			// Record this event for future reference integrity lookups.
			seenEvents[domain.EventLookupKey(evt.Type, string(evt.ID))] = true
			if refKey := extractSyncPayloadRefKey(evt); refKey != "" {
				seenEvents[refKey] = true
			}
		}
	}
}

// extractSyncPayloadRefKey extracts a lookup key from an event's payload
// for reference integrity during sync advisory validation.
func extractSyncPayloadRefKey(evt domain.Event) string {
	switch evt.Type {
	case domain.EventWorkPlanProposed:
		return domain.EventLookupKey(domain.EventWorkPlanProposed, string(evt.ID))
	case domain.EventWorkReviewRequested:
		var p domain.ReviewRequestedPayload
		if json.Unmarshal(evt.Payload, &p) == nil {
			return domain.EventLookupKey(domain.EventWorkReviewRequested, string(p.ReviewID))
		}
	case domain.EventWorkEvalRequested:
		var p domain.EvalRequestedPayload
		if json.Unmarshal(evt.Payload, &p) == nil {
			return domain.EventLookupKey(domain.EventWorkEvalRequested, string(p.EvalID))
		}
	case domain.EventWorkHandedOff:
		var p domain.HandedOffPayload
		if json.Unmarshal(evt.Payload, &p) == nil {
			return domain.EventLookupKey(domain.EventWorkHandedOff, string(p.HandoffID))
		}
	}
	return ""
}
