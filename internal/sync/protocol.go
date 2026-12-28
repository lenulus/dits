package sync

import "github.com/lenulus/dits/internal/domain"

// SyncRequest is sent by the client to the server.
type SyncRequest struct {
	NodeID      domain.NodeID      `json:"node_id"`
	ProjectKey  string             `json:"project_key"`
	Heads       []domain.EventID   `json:"heads"`
	Events      []domain.Event     `json:"events"`
	MetaVersion domain.MetaVersion `json:"meta_version"`
	Meta        *domain.MetaConfig `json:"meta,omitempty"`
	ActorID     domain.ActorID     `json:"actor_id,omitempty"`
	PublicKey   string             `json:"public_key,omitempty"`
	Names       []domain.ActorName `json:"actor_names,omitempty"`
	// SignedMeta is Meta again, if it is not what every project starts with. The
	// server takes new settings only from here.
	SignedMeta *SignedMeta `json:"signed_meta,omitempty"`
	// Keys are those that Events are signed with. They need no other source of
	// trust, because an actor ID is derived from its key.
	Keys map[domain.ActorID]string `json:"actor_keys,omitempty"`
	// Agreed, if set, makes this a short request: Heads and Names leave out what
	// both sides know since the last sync.
	Agreed *Agreed `json:"agreed,omitempty"`
}

// Agreed holds digests of what the client believes both sides have.
type Agreed struct {
	Heads     string `json:"heads"` // the server's, after the last sync
	SharedIDs string `json:"shared_ids"`
	Names     string `json:"actor_names"`
}

// SignedMeta is a project's settings, signed by who sends them.
type SignedMeta struct {
	Data      []byte `json:"data"` // a MetaConfig as JSON
	PublicKey string `json:"public_key"`
	Signature []byte `json:"signature"`
}

// SyncResponse is returned by the server to the client.
type SyncResponse struct {
	Events    []domain.Event                        `json:"events"`
	SharedIDs map[domain.WorkItemID]domain.SharedID `json:"shared_ids,omitempty"`
	Heads     []domain.EventID                      `json:"heads"`
	Meta      *domain.MetaConfig                    `json:"meta,omitempty"`
	Names     []domain.ActorName                    `json:"actor_names,omitempty"`
	// MetaRefused says why the server did not take the client's newer settings.
	MetaRefused string `json:"meta_refused,omitempty"`
	// Keys are those that Events are signed with.
	Keys map[domain.ActorID]string `json:"actor_keys,omitempty"`

	// State is a digest of all the server's heads, for the next short request.
	State string `json:"state,omitempty"`
	// Since is set in the answer to a short request, and repeats what it was
	// relative to. Heads then holds only new ones, HeadsRemoved those that are no
	// longer heads, and SharedIDs and Names can be left out if the client has them.
	Since        string           `json:"since,omitempty"`
	HeadsRemoved []domain.EventID `json:"heads_removed,omitempty"`
	// Forgotten means that the server did nothing with a short request, because it
	// does not remember the last sync as the client does. Heads are all it has.
	// The client must send a full request: see Engine.Restart.
	Forgotten bool `json:"forgotten,omitempty"`

	// Changed reports whether the request brought the server anything new. It is
	// for the server alone.
	Changed bool `json:"-"`
}
