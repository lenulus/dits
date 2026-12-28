package crypto

import (
	"crypto/ed25519"
	"encoding/json"
	"testing"
	"time"

	"github.com/lenulus/dits/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSignAndVerify(t *testing.T) {
	id, err := GenerateIdentity()
	require.NoError(t, err)

	privKey, err := id.PrivKey()
	require.NoError(t, err)
	pubKey, err := id.PubKey()
	require.NoError(t, err)

	e := &domain.Event{
		ID:             "evt_test001",
		WorkItemID:     "wrk_test001",
		Type:           domain.EventWorkCreated,
		ParentEventIDs: nil,
		MetaVersion:    1,
		ActorID:        id.ActorID,
		Timestamp:      time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC),
		Payload:        domain.MustMarshalPayload(domain.WorkCreatedPayload{Title: "Test", Kind: "task"}),
	}

	// Sign.
	require.NoError(t, SignEvent(e, "TEST", privKey))
	assert.NotEmpty(t, e.Signature)

	// Verify.
	valid, err := VerifyEvent(e, "TEST", pubKey)
	require.NoError(t, err)
	assert.True(t, valid)

	// Tamper and verify fails.
	e.Payload = domain.MustMarshalPayload(domain.WorkCreatedPayload{Title: "Tampered", Kind: "task"})
	valid, err = VerifyEvent(e, "TEST", pubKey)
	require.NoError(t, err)
	assert.False(t, valid)
}

func TestSignAndVerify_DifferentKey(t *testing.T) {
	id1, _ := GenerateIdentity()
	id2, _ := GenerateIdentity()

	privKey1, _ := id1.PrivKey()
	pubKey2, _ := id2.PubKey()

	e := &domain.Event{
		ID:         "evt_test002",
		WorkItemID: "wrk_test002",
		Type:       domain.EventWorkCommented,
		ActorID:    id1.ActorID,
		Timestamp:  time.Now().UTC(),
		Payload:    domain.MustMarshalPayload(domain.CommentPayload{Body: "Hello"}),
	}

	require.NoError(t, SignEvent(e, "TEST", privKey1))

	// Wrong key should fail.
	valid, _ := VerifyEvent(e, "TEST", pubKey2)
	assert.False(t, valid)
}

func TestCanonicalJSON_Deterministic(t *testing.T) {
	e := &domain.Event{
		ID:             "evt_test003",
		WorkItemID:     "wrk_test003",
		Type:           domain.EventWorkCreated,
		ParentEventIDs: []domain.EventID{"evt_parent1"},
		MetaVersion:    5,
		ActorID:        "actor_abc",
		Timestamp:      time.Date(2026, 1, 15, 8, 30, 0, 0, time.UTC),
		Payload:        domain.MustMarshalPayload(domain.WorkCreatedPayload{Title: "Test", Kind: "task"}),
	}

	json1, err := CanonicalEventJSON(e)
	require.NoError(t, err)

	json2, err := CanonicalEventJSON(e)
	require.NoError(t, err)

	assert.Equal(t, json1, json2, "canonical JSON should be deterministic")
}

func TestVerifyEvent_NoSignature(t *testing.T) {
	id, _ := GenerateIdentity()
	pubKey, _ := id.PubKey()

	e := &domain.Event{
		ID:         "evt_test004",
		WorkItemID: "wrk_test004",
		Type:       domain.EventWorkCreated,
		Payload:    domain.MustMarshalPayload(domain.WorkCreatedPayload{Title: "Test", Kind: "task"}),
	}

	_, err := VerifyEvent(e, "TEST", pubKey)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no signature")
}

func TestGenerateIdentity(t *testing.T) {
	id, err := GenerateIdentity()
	require.NoError(t, err)
	assert.NotEmpty(t, id.ActorID)
	assert.NotEmpty(t, id.PublicKey)
	assert.NotEmpty(t, id.PrivateKey)
	assert.Contains(t, string(id.ActorID), "actor_")
}

func TestSignature_CoversWhatMatters(t *testing.T) {
	id, err := GenerateIdentity()
	require.NoError(t, err)
	priv, err := id.PrivKey()
	require.NoError(t, err)
	pub, err := id.PubKey()
	require.NoError(t, err)
	event := func() *domain.Event {
		return &domain.Event{ID: "evt_1", WorkItemID: "wrk_1", Type: "work.x", ParentEventIDs: []domain.EventID{"b", "a"}, MetaVersion: 3, ActorID: id.ActorID,
			Timestamp: time.Date(2026, 1, 1, 0, 0, 0, 5, time.UTC), Payload: json.RawMessage(`{"b": {"y": 1.50, "x": [ {"d":1,"c":2} ]}, "a": "<é>"}`), EmittedBy: &domain.EmittedBy{ActorID: id.ActorID}}
	}
	signed := event()
	require.NoError(t, SignEvent(signed, "ONE", priv))
	valid := func(project string, change func(*domain.Event)) bool {
		e := event()
		e.Signature = signed.Signature
		change(e)
		ok, err := VerifyEvent(e, project, pub)
		return err == nil && ok
	}

	assert.True(t, valid("ONE", func(e *domain.Event) {}))
	assert.True(t, valid("ONE", func(e *domain.Event) {
		e.Payload = json.RawMessage(`{"a":"\u003c\u00e9>","b":{"x":[{"c":2,"d":1}],"y":1.50}}`)
		e.ParentEventIDs = []domain.EventID{"a", "b"}
	}), "the same content laid out differently")

	assert.False(t, valid("TWO", func(e *domain.Event) {}), "another project")
	for name, change := range map[string]func(*domain.Event){
		"id":        func(e *domain.Event) { e.ID = "evt_2" },
		"item":      func(e *domain.Event) { e.WorkItemID = "wrk_2" },
		"type":      func(e *domain.Event) { e.Type = "work.y" },
		"parents":   func(e *domain.Event) { e.ParentEventIDs = nil },
		"settings":  func(e *domain.Event) { e.MetaVersion = 4 },
		"actor":     func(e *domain.Event) { e.ActorID = "actor_2" },
		"time":      func(e *domain.Event) { e.Timestamp = e.Timestamp.Add(1) },
		"list":      func(e *domain.Event) { e.Payload = json.RawMessage(`{"b":{"y":1.50,"x":[]},"a":"<é>"}`) },
		"twice":     func(e *domain.Event) { e.Payload = append([]byte(`{"a":"other",`), e.Payload[1:]...) },
		"emitted":   func(e *domain.Event) { e.EmittedBy = nil },
		"downgrade": func(e *domain.Event) { e.Signature = e.Signature[1:] },
		"version":   func(e *domain.Event) { e.Signature = append([]byte{3}, e.Signature[1:]...) },
	} {
		assert.False(t, valid("ONE", change), name)
	}

	none, empty := event(), event()
	none.ParentEventIDs, empty.ParentEventIDs = nil, []domain.EventID{}
	require.NoError(t, SignEvent(none, "ONE", priv))
	empty.Signature = none.Signature
	ok, err := VerifyEvent(empty, "ONE", pub)
	require.NoError(t, err)
	assert.True(t, ok, "no parents are no parents")
}

func TestSignature_WithoutVersionStaysValid(t *testing.T) {
	id, _ := GenerateIdentity()
	priv, _ := id.PrivKey()
	pub, _ := id.PubKey()
	e := &domain.Event{ID: "evt_1", WorkItemID: "wrk_1", Type: "work.x", ActorID: id.ActorID, Payload: json.RawMessage(`{"a":1}`)}
	data, err := CanonicalEventJSON(e)
	require.NoError(t, err)
	assert.Equal(t, `{"actor_id":"`+string(id.ActorID)+`","event_type":"work.x","id":"evt_1","meta_version":0,"parent_event_ids":null,"payload":{"a":1},"timestamp":"0001-01-01T00:00:00Z","work_item_id":"wrk_1"}`, string(data))
	e.Signature = ed25519.Sign(priv, data)
	ok, err := VerifyEvent(e, "ANY", pub)
	require.NoError(t, err)
	assert.True(t, ok)
}
