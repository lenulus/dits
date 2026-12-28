package crypto

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"

	"github.com/lenulus/dits/internal/domain"
)

// A signature is a version byte and then the Ed25519 signature. Those made
// before there were versions have no such byte, and are still valid.
//
// Unlike them, version 2 covers the project, so that an event can't be copied to
// another project where the same key is in use, and starts with a text of its
// own, so that a signature made for something else can't pass for an event's. Nor
// does it depend on the layout of the payload or the order of the parents.
const (
	signatureV2     = 2
	eventV2Preamble = "dits event v2\n"
)

// SignEvent signs an event of a project.
func SignEvent(e *domain.Event, projectKey string, privKey ed25519.PrivateKey) error {
	signed, err := eventV2(e, projectKey)
	if err != nil {
		return fmt.Errorf("computing what to sign: %w", err)
	}
	e.Signature = append([]byte{signatureV2}, ed25519.Sign(privKey, signed)...)
	return nil
}

// VerifyEvent tells if an event of a project was signed with a key.
func VerifyEvent(e *domain.Event, projectKey string, pubKey ed25519.PublicKey) (bool, error) {
	var signed []byte
	var err error
	signature := e.Signature
	switch {
	case len(signature) == 0:
		return false, errors.New("event has no signature")
	case len(signature) == ed25519.SignatureSize:
		signed, err = CanonicalEventJSON(e)
	case len(signature) == 1+ed25519.SignatureSize && signature[0] == signatureV2:
		signature = signature[1:]
		signed, err = eventV2(e, projectKey)
	default:
		return false, errors.New("unknown kind of signature; this dits may be too old for it")
	}
	if err != nil {
		return false, fmt.Errorf("computing what was signed: %w", err)
	}
	return ed25519.Verify(pubKey, signed, signature), nil
}

// eventV2 returns what a version 2 signature covers.
func eventV2(e *domain.Event, projectKey string) ([]byte, error) {
	parents := append([]domain.EventID{}, e.ParentEventIDs...)
	slices.Sort(parents)
	m := map[string]any{
		"project_key":      projectKey,
		"id":               e.ID,
		"work_item_id":     e.WorkItemID,
		"type":             e.Type,
		"parent_event_ids": parents,
		"meta_version":     e.MetaVersion,
		"actor_id":         e.ActorID,
		"timestamp":        e.Timestamp.UTC().Format("2006-01-02T15:04:05.999999999Z"),
		"payload":          json.RawMessage(e.Payload),
	}
	if e.EmittedBy != nil {
		m["emitted_by"] = e.EmittedBy
	}
	data, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	data, err = canonicalJSON(data)
	return append([]byte(eventV2Preamble), data...), err
}

// canonicalJSON sorts the keys of all objects and leaves out whitespace. Numbers
// stay as written. A repeated key is an error, as readers differ in which of the
// values they take.
func canonicalJSON(data []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := jsonValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("more than one JSON value")
	}
	return json.Marshal(v) // sorts keys
}

func jsonValue(dec *json.Decoder) (any, error) {
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('['):
		list := []any{}
		for dec.More() {
			v, err := jsonValue(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
		_, err := dec.Token()
		return list, err
	case json.Delim('{'):
		object := map[string]any{}
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return nil, err
			}
			name := key.(string)
			if _, ok := object[name]; ok {
				return nil, fmt.Errorf("the key %q is there twice", name)
			}
			if object[name], err = jsonValue(dec); err != nil {
				return nil, err
			}
		}
		_, err := dec.Token()
		return object, err
	}
	return token, nil
}

// CanonicalEventJSON returns what signatures without a version cover: the event
// without its signature, with sorted keys but the payload as it is.
func CanonicalEventJSON(e *domain.Event) ([]byte, error) {
	m := map[string]any{
		"actor_id":         string(e.ActorID),
		"event_type":       string(e.Type),
		"id":               string(e.ID),
		"work_item_id":     string(e.WorkItemID),
		"meta_version":     e.MetaVersion,
		"parent_event_ids": e.ParentEventIDs,
		"payload":          json.RawMessage(e.Payload),
		"timestamp":        e.Timestamp.UTC().Format("2006-01-02T15:04:05.999999999Z"),
	}

	if e.EmittedBy != nil {
		m["emitted_by"] = e.EmittedBy
	}

	// Sort keys for deterministic output.
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Build ordered JSON manually for determinism.
	buf := []byte("{")
	for i, k := range keys {
		if i > 0 {
			buf = append(buf, ',')
		}
		keyJSON, _ := json.Marshal(k)
		buf = append(buf, keyJSON...)
		buf = append(buf, ':')

		valJSON, err := json.Marshal(m[k])
		if err != nil {
			return nil, fmt.Errorf("marshaling %s: %w", k, err)
		}
		buf = append(buf, valJSON...)
	}
	buf = append(buf, '}')

	return buf, nil
}
