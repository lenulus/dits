package domain

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReduce_BasicCreation(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Fix login bug", Body: "Login fails on Safari", Kind: "issue"}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)
	assert.Equal(t, WorkItemID("wrk_001"), wi.ID)
	assert.Equal(t, "Fix login bug", wi.Title)
	assert.Equal(t, "Login fails on Safari", wi.Body)
	assert.Equal(t, "issue", wi.Kind)
	assert.Equal(t, "open", wi.Status)
	assert.Equal(t, "medium", wi.Priority)
	assert.Equal(t, ActorID("actor_alice"), wi.CreatedBy)
	assert.Equal(t, 1, wi.EventCount)
}

func TestReduce_DefaultKind(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Test"}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)
	assert.Equal(t, "task", wi.Kind)
}

func TestReduce_FullLifecycle(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Bug", Body: "Desc", Kind: "issue"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkTitleSet,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_alice", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(TitleSetPayload{Title: "Login Bug"}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkLabelAdded,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_bob", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(LabelPayload{LabelSlug: "bug"}),
		},
		{
			ID: "evt_004", WorkItemID: "wrk_001", Type: EventWorkAssigned,
			ParentEventIDs: []EventID{"evt_003"},
			ActorID: "actor_alice", Timestamp: t0.Add(3 * time.Minute),
			Payload: MustMarshalPayload(AssignPayload{Assignee: "actor_bob"}),
		},
		{
			ID: "evt_005", WorkItemID: "wrk_001", Type: EventWorkCommented,
			ParentEventIDs: []EventID{"evt_004"},
			ActorID: "actor_bob", Timestamp: t0.Add(4 * time.Minute),
			Payload: MustMarshalPayload(CommentPayload{Body: "Working on it"}),
		},
		{
			ID: "evt_006", WorkItemID: "wrk_001", Type: EventWorkStatusSet,
			ParentEventIDs: []EventID{"evt_005"},
			ActorID: "actor_bob", Timestamp: t0.Add(5 * time.Minute),
			Payload: MustMarshalPayload(StatusSetPayload{From: "open", To: "in_progress"}),
		},
		{
			ID: "evt_007", WorkItemID: "wrk_001", Type: EventWorkClosed,
			ParentEventIDs: []EventID{"evt_006"},
			ActorID: "actor_bob", Timestamp: t0.Add(10 * time.Minute),
			Payload: MustMarshalPayload(ClosedPayload{Reason: "fixed"}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)
	assert.Equal(t, "Login Bug", wi.Title)
	assert.Equal(t, "closed", wi.Status)
	assert.Equal(t, []string{"bug"}, wi.Labels)
	assert.Equal(t, []ActorID{"actor_bob"}, wi.Assignees)
	assert.Len(t, wi.Comments, 1)
	assert.Equal(t, "Working on it", wi.Comments[0].Body)
	assert.NotNil(t, wi.ClosedAt)
	assert.Equal(t, 7, wi.EventCount)
}

func TestReduce_Reopen(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Test", Kind: "task"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkClosed,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_alice", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(ClosedPayload{}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkReopened,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_alice", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(struct{}{}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)
	assert.Equal(t, "open", wi.Status)
	assert.Nil(t, wi.ClosedAt)
}

func TestReduce_LabelAddRemove(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Test", Kind: "task"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkLabelAdded,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_alice", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(LabelPayload{LabelSlug: "bug"}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkLabelAdded,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_alice", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(LabelPayload{LabelSlug: "urgent"}),
		},
		// Duplicate add — idempotent
		{
			ID: "evt_004", WorkItemID: "wrk_001", Type: EventWorkLabelAdded,
			ParentEventIDs: []EventID{"evt_003"},
			ActorID: "actor_alice", Timestamp: t0.Add(3 * time.Minute),
			Payload: MustMarshalPayload(LabelPayload{LabelSlug: "bug"}),
		},
		{
			ID: "evt_005", WorkItemID: "wrk_001", Type: EventWorkLabelRemoved,
			ParentEventIDs: []EventID{"evt_004"},
			ActorID: "actor_alice", Timestamp: t0.Add(4 * time.Minute),
			Payload: MustMarshalPayload(LabelPayload{LabelSlug: "bug"}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)
	assert.Equal(t, []string{"urgent"}, wi.Labels)
}

func TestReduce_LeaseCycle(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	exp1 := t0.Add(5 * time.Minute)
	exp2 := t0.Add(10 * time.Minute)

	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Task", Kind: "execution"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkLeased,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent1", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(LeasedPayload{
				LeaseID: "lea_001", LeaseDurationSec: 300, LeaseExpiresAt: exp1, Generation: 1,
			}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkLeaseRenewed,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_agent1", Timestamp: t0.Add(4 * time.Minute),
			Payload: MustMarshalPayload(LeaseRenewedPayload{
				LeaseID: "lea_001", LeaseExpiresAt: exp2, Generation: 2,
			}),
		},
		{
			ID: "evt_004", WorkItemID: "wrk_001", Type: EventWorkLeaseReleased,
			ParentEventIDs: []EventID{"evt_003"},
			ActorID: "actor_agent1", Timestamp: t0.Add(8 * time.Minute),
			Payload: MustMarshalPayload(LeaseReleasedPayload{
				LeaseID: "lea_001", Reason: "done",
			}),
		},
	}

	// After lease
	wi, err := Reduce(events[:2])
	require.NoError(t, err)
	require.NotNil(t, wi.LeaseHolder)
	assert.Equal(t, ActorID("actor_agent1"), *wi.LeaseHolder)
	assert.Equal(t, exp1, *wi.LeaseExpiresAt)

	// After renew
	wi, err = Reduce(events[:3])
	require.NoError(t, err)
	assert.Equal(t, exp2, *wi.LeaseExpiresAt)

	// After release
	wi, err = Reduce(events)
	require.NoError(t, err)
	assert.Nil(t, wi.LeaseHolder)
	assert.Nil(t, wi.LeaseExpiresAt)
}

func TestReduce_ExecutionAttempt(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Run deploy", Kind: "execution"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkExecutionStarted,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent1", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(ExecutionStartedPayload{AttemptID: "atp_001"}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkCheckpointed,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_agent1", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(CheckpointedPayload{
				AttemptID: "atp_001", Summary: "Step 1 done", Progress: 0.5, NextStep: "Step 2",
			}),
		},
		{
			ID: "evt_004", WorkItemID: "wrk_001", Type: EventWorkCheckpointed,
			ParentEventIDs: []EventID{"evt_003"},
			ActorID: "actor_agent1", Timestamp: t0.Add(3 * time.Minute),
			Payload: MustMarshalPayload(CheckpointedPayload{
				AttemptID: "atp_001", Summary: "Step 2 done", Progress: 1.0,
			}),
		},
		{
			ID: "evt_005", WorkItemID: "wrk_001", Type: EventWorkExecutionCompleted,
			ParentEventIDs: []EventID{"evt_004"},
			ActorID: "actor_agent1", Timestamp: t0.Add(4 * time.Minute),
			Payload: MustMarshalPayload(ExecutionCompletedPayload{AttemptID: "atp_001", Summary: "Deploy succeeded"}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)

	require.Len(t, wi.Attempts, 1)
	assert.Equal(t, AttemptID("atp_001"), wi.Attempts[0].AttemptID)
	assert.Equal(t, uint32(1), wi.Attempts[0].Number)
	assert.Equal(t, "completed", wi.Attempts[0].Status)
	assert.NotNil(t, wi.Attempts[0].CompletedAt)
	assert.NotNil(t, wi.Attempts[0].LastCheckpoint)
	assert.Equal(t, EventID("evt_004"), *wi.Attempts[0].LastCheckpoint)

	// Attempt is completed, so no running attempt.
	assert.Nil(t, wi.CurrentAttempt, "no running attempt after completion")
	assert.True(t, wi.Attempts[0].Authoritative)

	require.Len(t, wi.Checkpoints, 2)
	assert.Equal(t, 0.5, wi.Checkpoints[0].Progress)
	assert.Equal(t, 1.0, wi.Checkpoints[1].Progress)
}

func TestReduce_FailedAttemptRetry(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Deploy", Kind: "execution"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkExecutionStarted,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent1", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(ExecutionStartedPayload{AttemptID: "atp_001"}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkExecutionFailed,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_agent1", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(ExecutionFailedPayload{AttemptID: "atp_001", Error: "timeout", Retryable: true}),
		},
		{
			ID: "evt_004", WorkItemID: "wrk_001", Type: EventWorkExecutionStarted,
			ParentEventIDs: []EventID{"evt_003"},
			ActorID: "actor_agent1", Timestamp: t0.Add(3 * time.Minute),
			Payload: MustMarshalPayload(ExecutionStartedPayload{AttemptID: "atp_002"}),
		},
		{
			ID: "evt_005", WorkItemID: "wrk_001", Type: EventWorkExecutionCompleted,
			ParentEventIDs: []EventID{"evt_004"},
			ActorID: "actor_agent1", Timestamp: t0.Add(4 * time.Minute),
			Payload: MustMarshalPayload(ExecutionCompletedPayload{AttemptID: "atp_002", Summary: "success"}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)

	require.Len(t, wi.Attempts, 2)
	assert.Equal(t, "failed", wi.Attempts[0].Status)
	assert.Equal(t, "completed", wi.Attempts[1].Status)
	assert.Equal(t, uint32(2), wi.Attempts[1].Number)
	// Both attempts completed/failed — no running attempt.
	assert.Nil(t, wi.CurrentAttempt, "no running attempt after all completed/failed")
}

func TestReduce_BlockedUnblocked(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Task", Kind: "task"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkBlocked,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_alice", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(BlockedPayload{Reason: "waiting for dependency"}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)
	assert.True(t, wi.Blocked)
	assert.Equal(t, "waiting for dependency", wi.BlockedReason)

	events = append(events, Event{
		ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkUnblocked,
		ParentEventIDs: []EventID{"evt_002"},
		ActorID: "actor_alice", Timestamp: t0.Add(2 * time.Minute),
		Payload: MustMarshalPayload(UnblockedPayload{Reason: "dependency resolved"}),
	})

	wi, err = Reduce(events)
	require.NoError(t, err)
	assert.False(t, wi.Blocked)
	assert.Empty(t, wi.BlockedReason)
}

func TestReduce_ObservationFindingRetraction(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Investigation", Kind: "investigation"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkObservationRecorded,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent1", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(ObservationRecordedPayload{
				Summary: "CPU spike at 10:00",
				Data:    json.RawMessage(`{"cpu_pct": 95}`),
			}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkFindingRecorded,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_agent1", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(FindingRecordedPayload{
				Statement:  "Memory leak in service X",
				Confidence: 0.8,
				Source:     "log analysis",
			}),
		},
		{
			ID: "evt_004", WorkItemID: "wrk_001", Type: EventWorkFindingRetracted,
			ParentEventIDs: []EventID{"evt_003"},
			ActorID: "actor_agent1", Timestamp: t0.Add(3 * time.Minute),
			Payload: MustMarshalPayload(FindingRetractedPayload{
				OriginalEventID: "evt_003",
				Reason:          "false positive",
			}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)

	require.Len(t, wi.Observations, 1)
	assert.Equal(t, "CPU spike at 10:00", wi.Observations[0].Summary)

	require.Len(t, wi.Findings, 1)
	assert.Equal(t, "Memory leak in service X", wi.Findings[0].Statement)
	assert.Equal(t, 0.8, wi.Findings[0].Confidence)
	assert.True(t, wi.Findings[0].Retracted)
}

func TestReduce_ArtifactAddRemove(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Test", Kind: "task"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkArtifactAdded,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_alice", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(ArtifactAddedPayload{
				ArtifactID: "art_001", ContentHash: "sha256:abcdef",
				Filename: "screenshot.png", MimeType: "image/png", SizeBytes: 12345,
				ArtifactType: "screenshot", SemanticRole: "evidence",
			}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkArtifactAdded,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_bob", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(ArtifactAddedPayload{
				ArtifactID: "art_002", ContentHash: "sha256:fedcba",
				Filename: "logs.txt", MimeType: "text/plain", SizeBytes: 5678,
				ArtifactType: "log",
			}),
		},
		// Duplicate — idempotent
		{
			ID: "evt_004", WorkItemID: "wrk_001", Type: EventWorkArtifactAdded,
			ParentEventIDs: []EventID{"evt_003"},
			ActorID: "actor_alice", Timestamp: t0.Add(3 * time.Minute),
			Payload: MustMarshalPayload(ArtifactAddedPayload{
				ArtifactID: "art_001", ContentHash: "sha256:abcdef",
				Filename: "screenshot.png", MimeType: "image/png", SizeBytes: 12345,
			}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)
	require.Len(t, wi.Artifacts, 2)
	assert.Equal(t, ArtifactID("art_001"), wi.Artifacts[0].ID)
	assert.Equal(t, "screenshot", wi.Artifacts[0].ArtifactType)
	assert.Equal(t, ArtifactID("art_002"), wi.Artifacts[1].ID)

	// Remove first artifact.
	events = append(events, Event{
		ID: "evt_005", WorkItemID: "wrk_001", Type: EventWorkArtifactRemoved,
		ParentEventIDs: []EventID{"evt_004"},
		ActorID: "actor_alice", Timestamp: t0.Add(4 * time.Minute),
		Payload: MustMarshalPayload(ArtifactRemovedPayload{ArtifactID: "art_001"}),
	})

	wi, err = Reduce(events)
	require.NoError(t, err)
	require.Len(t, wi.Artifacts, 1)
	assert.Equal(t, ArtifactID("art_002"), wi.Artifacts[0].ID)
}

func TestReduce_EvidenceAttached(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Investigation", Kind: "investigation"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkEvidenceAttached,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent1", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(EvidenceAttachedPayload{
				ArtifactID: "art_001", ContentHash: "sha256:abc",
				Filename: "trace.json", MimeType: "application/json", SizeBytes: 9999,
				ArtifactType: "trace", SemanticRole: "evidence",
				ProducedBy: &ProducedBy{ActorID: "actor_agent1", Tool: "profiler"},
			}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)
	require.Len(t, wi.Artifacts, 1)
	assert.Equal(t, "trace", wi.Artifacts[0].ArtifactType)
	assert.Equal(t, "evidence", wi.Artifacts[0].SemanticRole)
	require.NotNil(t, wi.Artifacts[0].ProducedBy)
	assert.Equal(t, "profiler", wi.Artifacts[0].ProducedBy.Tool)
}

func TestReduce_RelationAddRemove(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Test", Kind: "task"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkLinked,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_alice", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(RelationPayload{RelationType: "blocks", TargetWorkItem: "wrk_002"}),
		},
		// Duplicate — idempotent
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkLinked,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_alice", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(RelationPayload{RelationType: "blocks", TargetWorkItem: "wrk_002"}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)
	require.Len(t, wi.Relations, 1)
	assert.Equal(t, "blocks", wi.Relations[0].Type)
	assert.Equal(t, WorkItemID("wrk_002"), wi.Relations[0].TargetWorkItem)

	events = append(events, Event{
		ID: "evt_004", WorkItemID: "wrk_001", Type: EventWorkUnlinked,
		ParentEventIDs: []EventID{"evt_003"},
		ActorID: "actor_alice", Timestamp: t0.Add(3 * time.Minute),
		Payload: MustMarshalPayload(RelationPayload{RelationType: "blocks", TargetWorkItem: "wrk_002"}),
	})

	wi, err = Reduce(events)
	require.NoError(t, err)
	assert.Empty(t, wi.Relations)
}

func TestReduce_Empty(t *testing.T) {
	_, err := Reduce(nil)
	assert.Error(t, err)
}

func TestReduce_PlanningEvents(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Plan something", Kind: "plan"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkPlanProposed,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent1", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(PlanProposedPayload{Plan: "Do X then Y", Summary: "Two-step plan"}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkPlanAccepted,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_alice", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(PlanAcceptedPayload{PlanEventID: "evt_002"}),
		},
		{
			ID: "evt_004", WorkItemID: "wrk_001", Type: EventWorkDecisionRecorded,
			ParentEventIDs: []EventID{"evt_003"},
			ActorID: "actor_alice", Timestamp: t0.Add(3 * time.Minute),
			Payload: MustMarshalPayload(DecisionRecordedPayload{Decision: "Go with plan A", Rationale: "Lower risk"}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)
	assert.Equal(t, t0.Add(3*time.Minute), wi.UpdatedAt)
	assert.Equal(t, 4, wi.EventCount)
}

func TestReduce_HandoffReviewEvents(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Review task", Kind: "task"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkReviewRequested,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_alice", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(ReviewRequestedPayload{ReviewID: "rev_001", Scope: "code review"}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkReviewCompleted,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_bob", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(ReviewCompletedPayload{ReviewID: "rev_001", Verdict: "approve"}),
		},
		{
			ID: "evt_004", WorkItemID: "wrk_001", Type: EventWorkHandedOff,
			ParentEventIDs: []EventID{"evt_003"},
			ActorID: "actor_alice", Timestamp: t0.Add(3 * time.Minute),
			Payload: MustMarshalPayload(HandedOffPayload{
				HandoffID: "hof_001", From: "actor_alice", To: "actor_bob", Context: "Please deploy",
			}),
		},
		{
			ID: "evt_005", WorkItemID: "wrk_001", Type: EventWorkHandoffAccepted,
			ParentEventIDs: []EventID{"evt_004"},
			ActorID: "actor_bob", Timestamp: t0.Add(4 * time.Minute),
			Payload: MustMarshalPayload(HandoffAcceptedPayload{HandoffID: "hof_001"}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)
	assert.Equal(t, t0.Add(4*time.Minute), wi.UpdatedAt)
	assert.Equal(t, 5, wi.EventCount)
}

func TestReduce_ConcurrentAttempts(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Task", Kind: "execution"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkExecutionStarted,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent1", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(ExecutionStartedPayload{AttemptID: "atp_001"}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkExecutionStarted,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent2", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(ExecutionStartedPayload{AttemptID: "atp_002"}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)
	// Both attempts stored
	require.Len(t, wi.Attempts, 2)
	assert.Equal(t, AttemptID("atp_001"), wi.Attempts[0].AttemptID)
	assert.Equal(t, AttemptID("atp_002"), wi.Attempts[1].AttemptID)
	// CurrentAttempt is the last one in causal order
	require.NotNil(t, wi.CurrentAttempt)
	assert.Equal(t, AttemptID("atp_002"), *wi.CurrentAttempt)
}

func TestReduce_CommentWithProvenance(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Test", Kind: "task"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkCommented,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent1", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(CommentPayload{
				Body:       "Analysis complete",
				ProducedBy: &ProducedBy{ActorID: "actor_agent1", Model: "claude-3.5-sonnet"},
			}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)
	require.Len(t, wi.Comments, 1)
	require.NotNil(t, wi.Comments[0].ProducedBy)
	assert.Equal(t, "claude-3.5-sonnet", wi.Comments[0].ProducedBy.Model)
}

func TestReduce_EvalRequestedAndCompleted(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Eval test", Kind: "eval"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkEvalRequested,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent1", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(EvalRequestedPayload{
				EvalID: "evl_001", SubjectRef: "sha256:abc", Scope: "code quality",
			}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkEvalCompleted,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_agent1", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(EvalCompletedPayload{
				EvalID:      "evl_001",
				SubjectKind: "artifact",
				SubjectRef:  "sha256:abc",
				RubricRef:   "rubric_code_quality_v1",
				Summary:     "Code quality is good with minor issues",
				Metrics:     json.RawMessage(`{"score": 0.92, "issues": 2}`),
				Verdict:     "pass",
				ProducedBy:  &ProducedBy{ActorID: "actor_agent1", Model: "judge-model"},
			}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)

	require.Len(t, wi.Evals, 1)
	assert.Equal(t, EvalID("evl_001"), wi.Evals[0].EvalID)
	assert.Equal(t, "artifact", wi.Evals[0].SubjectKind)
	assert.Equal(t, "sha256:abc", wi.Evals[0].SubjectRef)
	assert.Equal(t, "rubric_code_quality_v1", wi.Evals[0].RubricRef)
	assert.Equal(t, "Code quality is good with minor issues", wi.Evals[0].Summary)
	assert.Equal(t, "pass", wi.Evals[0].Verdict)
	assert.JSONEq(t, `{"score": 0.92, "issues": 2}`, string(wi.Evals[0].Metrics))
	require.NotNil(t, wi.Evals[0].ProducedBy)
	assert.Equal(t, "judge-model", wi.Evals[0].ProducedBy.Model)
}

func TestReduce_SplitBrainLeaseLineage(t *testing.T) {
	// Two agents diverge offline and both lease + execute against the same work item.
	// After merge, only the winning lease lineage's attempts are authoritative.
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)

	createEvt := Event{
		ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
		ActorID: "actor_alice", Timestamp: t0,
		Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Split brain test", Kind: "execution"}),
	}

	// Branch A: agent1 leases and starts (earlier timestamp)
	leaseA := Event{
		ID: "evt_A1", WorkItemID: "wrk_001", Type: EventWorkLeased,
		ParentEventIDs: []EventID{"evt_001"},
		ActorID: "actor_agent1", Timestamp: t0.Add(1 * time.Minute),
		Payload: MustMarshalPayload(LeasedPayload{
			LeaseID: "lea_A", LeaseDurationSec: 300,
			LeaseExpiresAt: t0.Add(6 * time.Minute), Generation: 1,
		}),
	}
	startA := Event{
		ID: "evt_A2", WorkItemID: "wrk_001", Type: EventWorkExecutionStarted,
		ParentEventIDs: []EventID{"evt_A1"},
		ActorID: "actor_agent1", Timestamp: t0.Add(2 * time.Minute),
		Payload: MustMarshalPayload(ExecutionStartedPayload{AttemptID: "atp_A1"}),
	}
	cpA := Event{
		ID: "evt_A3", WorkItemID: "wrk_001", Type: EventWorkCheckpointed,
		ParentEventIDs: []EventID{"evt_A2"},
		ActorID: "actor_agent1", Timestamp: t0.Add(3 * time.Minute),
		Payload: MustMarshalPayload(CheckpointedPayload{AttemptID: "atp_A1", Summary: "A progress", Progress: 0.5}),
	}

	// Branch B: agent2 leases and starts (later timestamp — wins in causal order)
	leaseB := Event{
		ID: "evt_B1", WorkItemID: "wrk_001", Type: EventWorkLeased,
		ParentEventIDs: []EventID{"evt_001"},
		ActorID: "actor_agent2", Timestamp: t0.Add(1*time.Minute + 30*time.Second),
		Payload: MustMarshalPayload(LeasedPayload{
			LeaseID: "lea_B", LeaseDurationSec: 300,
			LeaseExpiresAt: t0.Add(6*time.Minute + 30*time.Second), Generation: 1,
		}),
	}
	startB := Event{
		ID: "evt_B2", WorkItemID: "wrk_001", Type: EventWorkExecutionStarted,
		ParentEventIDs: []EventID{"evt_B1"},
		ActorID: "actor_agent2", Timestamp: t0.Add(2*time.Minute + 30*time.Second),
		Payload: MustMarshalPayload(ExecutionStartedPayload{AttemptID: "atp_B1"}),
	}

	// After sync, all events are in the DAG. Causal order processes them:
	// evt_001 -> (concurrent: evt_A1 @ t+1m, evt_B1 @ t+1m30s)
	// In causal order, A1 comes before B1 (earlier timestamp).
	// Then A2, A3, B2 follow.
	// Last-writer-wins: B1 is later in causal order, so B's lease wins.
	events := CausalOrder([]Event{createEvt, leaseA, startA, cpA, leaseB, startB})

	wi, err := Reduce(events)
	require.NoError(t, err)

	// LeaseHolder should be agent2 (B won)
	require.NotNil(t, wi.LeaseHolder)
	assert.Equal(t, ActorID("actor_agent2"), *wi.LeaseHolder)

	// Both attempts exist
	require.Len(t, wi.Attempts, 2)

	// A's attempt is NOT authoritative (wrong lease holder)
	attemptA := findAttempt(wi.Attempts, "atp_A1")
	require.NotNil(t, attemptA)
	assert.False(t, attemptA.Authoritative, "A's attempt should be non-authoritative (losing lease)")
	assert.Equal(t, uint32(0), attemptA.Number, "non-authoritative attempt number should be 0")

	// B's attempt IS authoritative
	attemptB := findAttempt(wi.Attempts, "atp_B1")
	require.NotNil(t, attemptB)
	assert.True(t, attemptB.Authoritative, "B's attempt should be authoritative (winning lease)")
	assert.Equal(t, uint32(1), attemptB.Number, "authoritative attempt should be numbered 1")

	// CurrentAttempt should be B's (the authoritative running one)
	require.NotNil(t, wi.CurrentAttempt)
	assert.Equal(t, AttemptID("atp_B1"), *wi.CurrentAttempt)

	// Both checkpoints still exist (history preserved)
	assert.Len(t, wi.Checkpoints, 1) // only A had a checkpoint
}

func TestReduce_NoLeaseAllAttemptsAuthoritative(t *testing.T) {
	// When there's no lease conflict, all attempts should be authoritative.
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Normal", Kind: "execution"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkLeased,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent1", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(LeasedPayload{
				LeaseID: "lea_001", LeaseDurationSec: 300,
				LeaseExpiresAt: t0.Add(6 * time.Minute), Generation: 1,
			}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkExecutionStarted,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_agent1", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(ExecutionStartedPayload{AttemptID: "atp_001"}),
		},
		{
			ID: "evt_004", WorkItemID: "wrk_001", Type: EventWorkExecutionCompleted,
			ParentEventIDs: []EventID{"evt_003"},
			ActorID: "actor_agent1", Timestamp: t0.Add(3 * time.Minute),
			Payload: MustMarshalPayload(ExecutionCompletedPayload{AttemptID: "atp_001", Summary: "done"}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)

	require.Len(t, wi.Attempts, 1)
	assert.True(t, wi.Attempts[0].Authoritative)
	assert.Equal(t, uint32(1), wi.Attempts[0].Number)
}

func TestReduce_LeaseReleasedAllAttemptsAuthoritative(t *testing.T) {
	// After lease release, no active lease holder — all attempts authoritative.
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Released", Kind: "execution"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkLeased,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent1", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(LeasedPayload{
				LeaseID: "lea_001", LeaseDurationSec: 300,
				LeaseExpiresAt: t0.Add(6 * time.Minute), Generation: 1,
			}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkExecutionStarted,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_agent1", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(ExecutionStartedPayload{AttemptID: "atp_001"}),
		},
		{
			ID: "evt_004", WorkItemID: "wrk_001", Type: EventWorkLeaseReleased,
			ParentEventIDs: []EventID{"evt_003"},
			ActorID: "actor_agent1", Timestamp: t0.Add(3 * time.Minute),
			Payload: MustMarshalPayload(LeaseReleasedPayload{LeaseID: "lea_001", Reason: "done"}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)

	assert.Nil(t, wi.LeaseHolder)
	require.Len(t, wi.Attempts, 1)
	assert.True(t, wi.Attempts[0].Authoritative, "no active lease = all authoritative")
}

func TestReduce_OutcomeRetained(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Optimize", Kind: "execution"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkOutcomeRetained,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(OutcomeRetainedPayload{
				SubjectKind: "attempt", SubjectRef: "atp_001",
				Reason: "Passed all evals", EvalRef: "evl_001",
			}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)

	require.Len(t, wi.Outcomes, 1)
	assert.Equal(t, "retained", wi.Outcomes[0].Decision)
	assert.Equal(t, "attempt", wi.Outcomes[0].SubjectKind)
	assert.Equal(t, "atp_001", wi.Outcomes[0].SubjectRef)
	assert.Equal(t, "evl_001", wi.Outcomes[0].EvalRef)
	require.NotNil(t, wi.RetainedOutcomeRef)
	assert.Equal(t, "atp_001", *wi.RetainedOutcomeRef)
}

func TestReduce_OutcomeDiscardedClearsRetained(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Test", Kind: "execution"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkOutcomeRetained,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(OutcomeRetainedPayload{
				SubjectKind: "artifact", SubjectRef: "sha256:abc",
			}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkOutcomeDiscarded,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_agent", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(OutcomeDiscardedPayload{
				SubjectKind: "artifact", SubjectRef: "sha256:abc",
				Reason: "Better version available",
			}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)

	require.Len(t, wi.Outcomes, 2)
	assert.Equal(t, "retained", wi.Outcomes[0].Decision)
	assert.Equal(t, "discarded", wi.Outcomes[1].Decision)
	assert.Nil(t, wi.RetainedOutcomeRef, "discarding retained ref should clear it")
}

func TestReduce_OutcomeDiscardDifferentRef(t *testing.T) {
	t0 := time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)
	events := []Event{
		{
			ID: "evt_001", WorkItemID: "wrk_001", Type: EventWorkCreated,
			ActorID: "actor_alice", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "Test", Kind: "execution"}),
		},
		{
			ID: "evt_002", WorkItemID: "wrk_001", Type: EventWorkOutcomeRetained,
			ParentEventIDs: []EventID{"evt_001"},
			ActorID: "actor_agent", Timestamp: t0.Add(1 * time.Minute),
			Payload: MustMarshalPayload(OutcomeRetainedPayload{
				SubjectKind: "attempt", SubjectRef: "atp_002",
			}),
		},
		{
			ID: "evt_003", WorkItemID: "wrk_001", Type: EventWorkOutcomeDiscarded,
			ParentEventIDs: []EventID{"evt_002"},
			ActorID: "actor_agent", Timestamp: t0.Add(2 * time.Minute),
			Payload: MustMarshalPayload(OutcomeDiscardedPayload{
				SubjectKind: "attempt", SubjectRef: "atp_001",
				Reason: "Failed eval",
			}),
		},
	}

	wi, err := Reduce(events)
	require.NoError(t, err)

	require.Len(t, wi.Outcomes, 2)
	// Discarding atp_001 should NOT clear RetainedOutcomeRef (which is atp_002).
	require.NotNil(t, wi.RetainedOutcomeRef)
	assert.Equal(t, "atp_002", *wi.RetainedOutcomeRef)
}

// A holder's renewal that lands after a concurrent lease won must not change
// the winner's expiry.
func TestReduce_RenewalOfSupersededLeaseIgnored(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	winnerExpiry := t0.Add(10 * time.Minute)
	wi, err := Reduce(CausalOrder([]Event{
		{ID: "evt_1", WorkItemID: "wrk_1", Type: EventWorkCreated, ActorID: "a", Timestamp: t0,
			Payload: MustMarshalPayload(WorkCreatedPayload{Title: "t", Kind: "task"})},
		{ID: "evt_2", WorkItemID: "wrk_1", Type: EventWorkLeased, ActorID: "a", Timestamp: t0.Add(time.Minute),
			ParentEventIDs: []EventID{"evt_1"},
			Payload:        MustMarshalPayload(LeasedPayload{LeaseID: "lea_a", LeaseExpiresAt: t0.Add(6 * time.Minute), Generation: 1})},
		{ID: "evt_3", WorkItemID: "wrk_1", Type: EventWorkLeased, ActorID: "b", Timestamp: t0.Add(2 * time.Minute),
			ParentEventIDs: []EventID{"evt_1"},
			Payload:        MustMarshalPayload(LeasedPayload{LeaseID: "lea_b", LeaseExpiresAt: winnerExpiry, Generation: 1})},
		{ID: "evt_4", WorkItemID: "wrk_1", Type: EventWorkLeaseRenewed, ActorID: "a", Timestamp: t0.Add(3 * time.Minute),
			ParentEventIDs: []EventID{"evt_2"},
			Payload:        MustMarshalPayload(LeaseRenewedPayload{LeaseID: "lea_a", LeaseExpiresAt: t0.Add(time.Hour), Generation: 2})},
	}))
	require.NoError(t, err)
	assert.Equal(t, ActorID("b"), *wi.LeaseHolder)
	assert.Equal(t, winnerExpiry, *wi.LeaseExpiresAt)
	assert.Equal(t, uint64(1), wi.LeaseGeneration)
}

// Two actors lease offline and b's lease wins. Only a release of b's lease by
// b may clear it.
func TestReduce_ReleaseOfSupersededLeaseIgnored(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	lease := func(id EventID, actor ActorID, leaseID LeaseID, min int) Event {
		return Event{ID: id, WorkItemID: "wrk_1", Type: EventWorkLeased, ActorID: actor,
			Timestamp: t0.Add(time.Duration(min) * time.Minute), ParentEventIDs: []EventID{"evt_1"},
			Payload: MustMarshalPayload(LeasedPayload{LeaseID: leaseID, LeaseExpiresAt: t0.Add(time.Hour), Generation: 1})}
	}
	cases := []struct {
		name    string
		actor   ActorID
		leaseID LeaseID
		parent  EventID
		held    bool
	}{
		{"loser, with lease ID", "a", "lea_a", "evt_2", true},
		{"loser, older event without lease ID", "a", "", "evt_2", true},
		{"winner, stale lease ID", "b", "lea_old", "evt_3", true},
		{"winner, with lease ID", "b", "lea_b", "evt_3", false},
		{"winner, older event without lease ID", "b", "", "evt_3", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wi, err := Reduce(CausalOrder([]Event{
				{ID: "evt_1", WorkItemID: "wrk_1", Type: EventWorkCreated, ActorID: "a", Timestamp: t0,
					Payload: MustMarshalPayload(WorkCreatedPayload{Title: "t", Kind: "task"})},
				lease("evt_2", "a", "lea_a", 1),
				lease("evt_3", "b", "lea_b", 2),
				{ID: "evt_4", WorkItemID: "wrk_1", Type: EventWorkLeaseReleased, ActorID: tc.actor,
					Timestamp: t0.Add(3 * time.Minute), ParentEventIDs: []EventID{tc.parent},
					Payload: MustMarshalPayload(LeaseReleasedPayload{LeaseID: tc.leaseID})},
			}))
			require.NoError(t, err)
			if !tc.held {
				assert.Nil(t, wi.LeaseHolder)
				assert.True(t, IsReady(wi, openStatuses))
				return
			}
			require.NotNil(t, wi.LeaseHolder, "winner's lease was cleared")
			assert.Equal(t, ActorID("b"), *wi.LeaseHolder)
			assert.Equal(t, LeaseID("lea_b"), *wi.LeaseID)
			assert.False(t, IsReady(wi, openStatuses))
		})
	}
}

// TestReduce_AttemptsKeepTheirLease uses events written as "id<parents actor kind",
// one minute apart.
func TestReduce_AttemptsKeepTheirLease(t *testing.T) {
	type want struct {
		number  uint32
		current bool
	}
	for _, tc := range []struct {
		name   string
		events string
		want   map[string]want
	}{
		{"a later lease keeps a finished attempt",
			"l1<c a lease; s1<l1 a start; d1<s1 a done; r1<d1 a release; l2<r1 b lease",
			map[string]want{"s1": {1, false}}},
		{"and is followed by the next number",
			"l1<c a lease; s1<l1 a start; d1<s1 a done; r1<d1 a release; l2<r1 b lease; s2<l2 b start",
			map[string]want{"s1": {1, false}, "s2": {2, true}}},
		{"taking over after a lease ran out leaves the old attempt running, but not current",
			"l1<c a lease; s1<l1 a start; l2<s1 b lease",
			map[string]want{"s1": {1, false}}},
		{"the losing branch stays beaten after both are released",
			"l1<c a lease; l2<c b lease; s1<l1 a start; s2<l2 b start; r1<s1 a release; r2<s2 b release",
			map[string]want{"s1": {0, false}, "s2": {1, true}}},
		{"also when someone leases the merged history",
			"l1<c a lease; l2<c b lease; s1<l1 a start; s2<l2 b start; r1<s1 a release; r2<s2 b release; l3<r1,r2 a lease; s3<l3 a start",
			map[string]want{"s1": {0, false}, "s2": {1, false}, "s3": {2, true}}},
		{"a branch that leads to the last lease stands as a whole",
			"l1<c a lease; s1<l1 a start; r1<s1 a release; l2<c b lease; s2<l2 b start; l3<r1 d lease; s3<l3 d start",
			map[string]want{"s1": {1, false}, "s2": {0, false}, "s3": {2, true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			events := []Event{{ID: "c", WorkItemID: "wrk_1", Type: EventWorkCreated, ActorID: "a", Timestamp: t0,
				Payload: MustMarshalPayload(WorkCreatedPayload{Title: "x", Kind: "task"})}}
			for i, line := range strings.Split(tc.events, "; ") {
				f := strings.Fields(line)
				id, parents, _ := strings.Cut(f[0], "<")
				e := Event{ID: EventID(id), WorkItemID: "wrk_1", ActorID: ActorID(f[1]), Timestamp: t0.Add(time.Duration(i+1) * time.Minute)}
				for _, p := range strings.Split(parents, ",") {
					e.ParentEventIDs = append(e.ParentEventIDs, EventID(p))
				}
				switch f[2] {
				case "lease":
					e.Type, e.Payload = EventWorkLeased, MustMarshalPayload(LeasedPayload{LeaseID: LeaseID(id), Generation: 1})
				case "release":
					e.Type, e.Payload = EventWorkLeaseReleased, MustMarshalPayload(LeaseReleasedPayload{LeaseID: LeaseID("l" + id[1:])})
				case "start":
					e.Type, e.Payload = EventWorkExecutionStarted, MustMarshalPayload(ExecutionStartedPayload{AttemptID: AttemptID(id)})
				case "done":
					e.Type, e.Payload = EventWorkExecutionCompleted, MustMarshalPayload(ExecutionCompletedPayload{AttemptID: AttemptID("s" + id[1:])})
				}
				events = append(events, e)
			}
			wi, err := Reduce(CausalOrder(events))
			require.NoError(t, err)
			got := map[string]want{}
			for _, a := range wi.Attempts {
				assert.Equal(t, a.Number > 0, a.Authoritative)
				got[string(a.AttemptID)] = want{a.Number, wi.CurrentAttempt != nil && *wi.CurrentAttempt == a.AttemptID}
			}
			assert.Equal(t, tc.want, got)

			// Whoever holds the lease can start, whatever others left running.
			if wi.LeaseHolder != nil && wi.CurrentAttempt == nil {
				require.NoError(t, ValidateProtocol(Event{Type: EventWorkExecutionStarted, ActorID: *wi.LeaseHolder,
					Payload: MustMarshalPayload(ExecutionStartedPayload{AttemptID: "new"})}, wi))
			}
		})
	}
}
