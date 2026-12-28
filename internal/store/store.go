package store

import (
	"context"
	"fmt"
	"time"

	"github.com/lenulus/dits/internal/domain"
)

type WorkItemFilter struct {
	Status    string
	Statuses  []string // multi-status match (OR); used by ready=true
	Kind      string
	Label     string
	Assignee  domain.ActorID
	ClaimedBy domain.ActorID // filter by lease holder
	Blocked   *bool
	Ready     *bool // open-category + no lease + not blocked
	Query     string
	Limit     int
	Offset    int
}

type EventFilter struct {
	WorkItemID domain.WorkItemID
	Since      time.Time
	Type       domain.EventType
	ActorID    domain.ActorID
	Limit      int
}

type EventStore interface {
	AppendEvents(ctx context.Context, events []domain.Event) error
	GetEvent(ctx context.Context, id domain.EventID) (*domain.Event, error)
	GetEventsForWorkItem(ctx context.Context, workItemID domain.WorkItemID) ([]domain.Event, error)
	GetHeads(ctx context.Context, workItemID domain.WorkItemID) ([]domain.EventID, error)
	GetAllHeads(ctx context.Context) ([]domain.EventID, error)
	HasEvent(ctx context.Context, id domain.EventID) (bool, error)
	GetAffectedWorkItemIDs(ctx context.Context, events []domain.Event) ([]domain.WorkItemID, error)
	ListEvents(ctx context.Context, filter EventFilter) ([]domain.Event, error)
}

// SharedIDChange records a work item whose shared ID was set or replaced.
// Old is empty if the item had no shared ID before.
type SharedIDChange struct {
	WorkItemID domain.WorkItemID `json:"work_item_id"`
	Title      string            `json:"title"`
	Old        domain.SharedID   `json:"old_shared_id,omitempty"`
	New        domain.SharedID   `json:"new_shared_id"`
}

type WorkItemStore interface {
	UpsertWorkItem(ctx context.Context, workItem *domain.WorkItem) error
	GetWorkItem(ctx context.Context, id domain.WorkItemID) (*domain.WorkItem, error)
	GetWorkItemBySharedID(ctx context.Context, id domain.SharedID) (*domain.WorkItem, error)
	ListWorkItems(ctx context.Context, filter WorkItemFilter) ([]domain.WorkItem, error)
	AllocateSharedID(ctx context.Context, workItemID domain.WorkItemID, projectKey string) (domain.SharedID, error)
	// GetSharedIDs returns the shared ID of every work item that has one.
	GetSharedIDs(ctx context.Context) (map[domain.WorkItemID]domain.SharedID, error)
	// ApplySharedIDs adopts server-assigned shared IDs, replacing provisional
	// local ones, and returns every work item whose shared ID changed.
	ApplySharedIDs(ctx context.Context, assigned map[domain.WorkItemID]domain.SharedID) ([]SharedIDChange, error)
	// NextLeaseExpiry returns when the first of the leases still held runs out;
	// zero: there are none.
	NextLeaseExpiry(ctx context.Context) (time.Time, error)
	GetArtifactsByHash(ctx context.Context, contentHash string) ([]domain.Artifact, error)
}

type MetaStore interface {
	GetCurrentMeta(ctx context.Context) (*domain.MetaConfig, error)
	SaveMeta(ctx context.Context, meta *domain.MetaConfig) error
	SaveMetaIfVersion(ctx context.Context, meta *domain.MetaConfig, expectedVersion domain.MetaVersion) error
}

var ErrMetaConflict = fmt.Errorf("meta version conflict: not at HEAD")

type ActorStore interface {
	RegisterActor(ctx context.Context, actorID domain.ActorID, publicKey string, nodeID domain.NodeID) error
	GetActorPublicKey(ctx context.Context, actorID domain.ActorID) (string, error)
	// SaveActorName stores a verified name, unless a later one is there.
	SaveActorName(ctx context.Context, name domain.ActorName) error
	GetActorNames(ctx context.Context) ([]domain.ActorName, error)
}

// SyncState holds digests of what a sync agreed on. Heads is empty if the next
// sync has to send everything.
type SyncState struct {
	Heads, Names string
}

type SyncStore interface {
	GetRemoteHeads(ctx context.Context, nodeID domain.NodeID) ([]domain.EventID, error)
	SetRemoteHeads(ctx context.Context, nodeID domain.NodeID, heads []domain.EventID) error
	// GetSyncState returns what the last sync with a node agreed on, and
	// SetSyncState stores it, after SetRemoteHeads.
	GetSyncState(ctx context.Context, nodeID domain.NodeID) (SyncState, error)
	SetSyncState(ctx context.Context, nodeID domain.NodeID, state SyncState) error
	// GetLastSync returns when heads were last set for the node; zero: never.
	GetLastSync(ctx context.Context, nodeID domain.NodeID) (time.Time, error)
	GetSyncRemoteURL(ctx context.Context, nodeID domain.NodeID) (string, error)
	SetSyncRemote(ctx context.Context, nodeID domain.NodeID, url string) error
}

type OverlayStore interface {
	SetAnnotation(ctx context.Context, workItemID domain.WorkItemID, key, value string) error
	GetAnnotations(ctx context.Context, workItemID domain.WorkItemID) (map[string]string, error)
	DeleteAnnotation(ctx context.Context, workItemID domain.WorkItemID, key string) error
	AddPrivateLabel(ctx context.Context, workItemID domain.WorkItemID, label string) error
	RemovePrivateLabel(ctx context.Context, workItemID domain.WorkItemID, label string) error
	GetPrivateLabels(ctx context.Context, workItemID domain.WorkItemID) ([]string, error)
}

type DB interface {
	EventStore
	WorkItemStore
	MetaStore
	SyncStore
	ActorStore
	OverlayStore
	// InTx runs f with a store whose every read and write is part of one
	// transaction. If f fails, nothing that it wrote remains.
	InTx(ctx context.Context, f func(DB) error) error
	Close() error
}
