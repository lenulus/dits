package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lenulus/dits/internal/domain"
)

// loadCollections fills in what is stored in tables other than work_items, with
// one query for each table however many items there are.
func (s *Store) loadCollections(ctx context.Context, items []*domain.WorkItem) error {
	if len(items) == 0 {
		return nil
	}
	l := loader{ctx: ctx, q: s.q, items: make(map[string]*domain.WorkItem, len(items))}
	ids := make([]string, len(items))
	for i, wi := range items {
		ids[i] = string(wi.ID)
		l.items[ids[i]] = wi
	}
	l.ids = jsonList(ids)

	load(&l, "work_item_labels", "label_slug", "label_slug",
		func(wi *domain.WorkItem) *[]string { return &wi.Labels },
		func(v *string) []any { return []any{v} })
	load(&l, "work_item_assignees", "actor_id", "actor_id",
		func(wi *domain.WorkItem) *[]domain.ActorID { return &wi.Assignees },
		func(v *domain.ActorID) []any { return []any{v} })
	load(&l, "work_item_comments", "event_id, actor_id, body, produced_by, timestamp", "timestamp, rowid",
		func(wi *domain.WorkItem) *[]domain.Comment { return &wi.Comments },
		func(v *domain.Comment) []any {
			return []any{&v.EventID, &v.ActorID, &v.Body, asJSON{&v.ProducedBy}, asTime{&v.Timestamp}}
		})
	load(&l, "work_item_artifacts", artifactColumns, "added_at, rowid",
		func(wi *domain.WorkItem) *[]domain.Artifact { return &wi.Artifacts }, artifactFields)
	load(&l, "work_item_relations", "relation_type, target_work_item", "relation_type, target_work_item",
		func(wi *domain.WorkItem) *[]domain.Relation { return &wi.Relations },
		func(v *domain.Relation) []any { return []any{&v.Type, &v.TargetWorkItem} })
	load(&l, "work_item_checkpoints", "event_id, attempt_id, summary, progress, next_step, data, timestamp", "timestamp, rowid",
		func(wi *domain.WorkItem) *[]domain.Checkpoint { return &wi.Checkpoints },
		func(v *domain.Checkpoint) []any {
			return []any{&v.EventID, &v.AttemptID, &v.Summary, &v.Progress, &v.NextStep, asJSON{&v.Data}, asTime{&v.Timestamp}}
		})
	load(&l, "work_item_observations", "event_id, summary, data, produced_by, timestamp", "timestamp, rowid",
		func(wi *domain.WorkItem) *[]domain.Observation { return &wi.Observations },
		func(v *domain.Observation) []any {
			return []any{&v.EventID, &v.Summary, asJSON{&v.Data}, asJSON{&v.ProducedBy}, asTime{&v.Timestamp}}
		})
	load(&l, "work_item_findings", "event_id, statement, confidence, source, evidence_refs, produced_by, retracted, timestamp", "timestamp, rowid",
		func(wi *domain.WorkItem) *[]domain.Finding { return &wi.Findings },
		func(v *domain.Finding) []any {
			return []any{&v.EventID, &v.Statement, &v.Confidence, &v.Source, asJSON{&v.EvidenceRefs}, asJSON{&v.ProducedBy}, &v.Retracted, asTime{&v.Timestamp}}
		})
	load(&l, "work_item_attempts", "attempt_id, number, actor_id, started_at, completed_at, status, last_checkpoint, authoritative, COALESCE(summary, '')", "number, rowid",
		func(wi *domain.WorkItem) *[]domain.ExecutionAttempt { return &wi.Attempts },
		func(v *domain.ExecutionAttempt) []any {
			return []any{&v.AttemptID, &v.Number, &v.ActorID, asTime{&v.StartedAt}, asOptionalTime{&v.CompletedAt}, &v.Status, &v.LastCheckpoint, &v.Authoritative, &v.Summary}
		})
	load(&l, "work_item_evals", "eval_id, event_id, subject_kind, subject_ref, rubric_ref, summary, metrics, verdict, produced_by, timestamp, scope, requested_by, requested_at", "timestamp, rowid",
		func(wi *domain.WorkItem) *[]domain.Eval { return &wi.Evals },
		func(v *domain.Eval) []any {
			return []any{&v.EvalID, &v.EventID, &v.SubjectKind, &v.SubjectRef, &v.RubricRef, &v.Summary, asJSON{&v.Metrics}, &v.Verdict, asJSON{&v.ProducedBy}, asTime{&v.Timestamp},
				&v.Scope, &v.RequestedBy, asOptionalTime{&v.RequestedAt}}
		})
	load(&l, "work_item_outcomes", "event_id, subject_kind, subject_ref, decision, reason, eval_ref, actor_id, timestamp", "timestamp, rowid",
		func(wi *domain.WorkItem) *[]domain.Outcome { return &wi.Outcomes },
		func(v *domain.Outcome) []any {
			return []any{&v.EventID, &v.SubjectKind, &v.SubjectRef, &v.Decision, &v.Reason, &v.EvalRef, &v.ActorID, asTime{&v.Timestamp}}
		})
	return l.err
}

const artifactColumns = "artifact_id, content_hash, filename, mime_type, size_bytes, artifact_type, semantic_role, produced_by, added_by, added_at"

func artifactFields(v *domain.Artifact) []any {
	return []any{&v.ID, &v.ContentHash, &v.Filename, &v.MimeType, &v.SizeBytes, &v.ArtifactType, &v.SemanticRole, asJSON{&v.ProducedBy}, &v.AddedBy, asTime{&v.AddedAt}}
}

type loader struct {
	ctx   context.Context
	q     querier
	items map[string]*domain.WorkItem
	ids   string // of the items, as a JSON list
	err   error  // the first; nothing is loaded after it
}

// load reads one table into the items' lists. The lists are never nil, so that
// they are [] in JSON.
func load[T any](l *loader, table, columns, order string, list func(*domain.WorkItem) *[]T, fields func(*T) []any) {
	if l.err != nil {
		return
	}
	for _, wi := range l.items {
		*list(wi) = []T{}
	}
	rows, err := l.q.QueryContext(l.ctx, `SELECT work_item_id, `+columns+` FROM `+table+
		` WHERE work_item_id IN (SELECT value FROM json_each(?)) ORDER BY `+order, l.ids)
	if err != nil {
		l.err = fmt.Errorf("reading %s: %w", table, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var v T
		if err := rows.Scan(append([]any{&id}, fields(&v)...)...); err != nil {
			l.err = fmt.Errorf("reading %s: %w", table, err)
			return
		}
		to := list(l.items[id])
		*to = append(*to, v)
	}
	l.err = rows.Err()
}

func jsonList(items any) string { return string(domain.MustMarshalPayload(items)) }

func text(src any) (string, error) {
	switch v := src.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	case []byte:
		return string(v), nil
	}
	return "", fmt.Errorf("want text, not %T", src)
}

// asJSON scans a JSON column. NULL leaves the destination as it is.
type asJSON struct{ dst any }

func (j asJSON) Scan(src any) error {
	s, err := text(src)
	if err != nil || s == "" {
		return err
	}
	return json.Unmarshal([]byte(s), j.dst)
}

type asTime struct{ dst *time.Time }

func (t asTime) Scan(src any) error {
	s, err := text(src)
	if err != nil || s == "" {
		return err
	}
	*t.dst, err = time.Parse(time.RFC3339Nano, s)
	return err
}

type asOptionalTime struct{ dst **time.Time }

func (t asOptionalTime) Scan(src any) error {
	if src == nil {
		return nil
	}
	*t.dst = new(time.Time)
	return asTime{*t.dst}.Scan(src)
}
