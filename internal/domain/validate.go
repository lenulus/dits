package domain

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ValidateEvent checks that an event's references (kinds, labels, statuses, priorities,
// artifact types, relation types) are valid against the given meta configuration.
func ValidateEvent(e Event, meta *MetaConfig) error {
	if meta == nil {
		return nil
	}

	switch e.Type {
	case EventWorkCreated:
		var p WorkCreatedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		if p.Kind != "" && !meta.HasWorkKind(p.Kind) {
			return unknownSlug("work kind", p.Kind, meta.WorkKinds, func(k WorkKind) string { return k.Slug })
		}
		if p.Status != "" && !meta.HasStatus(p.Status) {
			return fmt.Errorf("unknown status %q", p.Status)
		}

	case EventWorkStatusSet:
		var p StatusSetPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		if !meta.HasStatus(p.To) {
			return fmt.Errorf("unknown status %q", p.To)
		}

	case EventWorkLabelAdded:
		var p LabelPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		if !meta.HasLabel(p.LabelSlug) {
			return fmt.Errorf("%w (add one with: dits meta label add %s)",
				unknownSlug("label", p.LabelSlug, meta.Labels, func(l Label) string { return l.Slug }), p.LabelSlug)
		}

	case EventWorkPrioritySet:
		var p PrioritySetPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		if !meta.HasPriority(p.Priority) {
			return unknownSlug("priority", p.Priority, meta.Priorities, func(p string) string { return p })
		}

	case EventWorkArtifactAdded:
		var p ArtifactAddedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		if p.ArtifactType != "" && !meta.HasArtifactType(p.ArtifactType) {
			return unknownSlug("artifact type", p.ArtifactType, meta.ArtifactTypes, func(t ArtifactType) string { return t.Slug })
		}

	case EventWorkEvidenceAttached:
		var p EvidenceAttachedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		if p.ArtifactType != "" && !meta.HasArtifactType(p.ArtifactType) {
			return unknownSlug("artifact type", p.ArtifactType, meta.ArtifactTypes, func(t ArtifactType) string { return t.Slug })
		}

	case EventWorkLinked, EventWorkUnlinked:
		var p RelationPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		// A project that defines no relation types allows any.
		if len(meta.RelationTypes) > 0 && !meta.HasRelationType(p.RelationType) {
			return unknownSlug("relation type", p.RelationType, meta.RelationTypes, func(r RelationType) string { return r.Slug })
		}
	}

	return nil
}

func unknownSlug[T any](what, got string, known []T, slug func(T) string) error {
	names := make([]string, len(known))
	for i, k := range known {
		names[i] = slug(k)
	}
	if len(names) == 0 {
		return fmt.Errorf("unknown %s %q; this project defines none", what, got)
	}
	return fmt.Errorf("unknown %s %q; use one of: %s", what, got, strings.Join(names, ", "))
}
