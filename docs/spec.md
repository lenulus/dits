# DITS Specification

**Version:** 2.0
**Status:** Implemented

---

## 1. Overview

DITS (Distributed Coordination Substrate) is a hybrid, local-first coordination system that combines:

- Append-only, event-sourced work item history
- Coordinated identity and schema (meta configuration)
- Deterministic synchronization and reconciliation
- Content-addressed artifact storage
- Cryptographic event signatures
- Agent-native coordination primitives (leases, attempts, checkpoints, findings)

The system separates:

- **Data Plane** (work item events) — distributed, mergeable
- **Control Plane** (meta configuration) — coordinated, versioned
- **Coordination Layer** (leases, attempts) — materialized from events
- **Private Layer** (overlay) — non-replicated user state
- **Blob Store** (artifacts) — content-addressed, synced separately

---

## 2. Identity Model

### 2.1 Work Item ID

Globally unique, client-generated. Format: `wrk_<ULID>`.

Properties: immutable, never reused, primary reference key.

### 2.2 Shared ID

Server-assigned, human-friendly. Format: `<PROJECT_KEY>-<N>` (e.g., `PROJ-42`).

Properties: monotonic, stable, may contain gaps, never reused. A client also numbers new items locally so they are usable offline, but that number is **provisional** until the item is synced: the server's assignment replaces it, and the provisional number may then belong to a different item. Use the Work Item ID for durable references to unsynced items. Shared IDs are server-assigned metadata propagated via the `SharedIDs` map in sync responses — they are not events in the work item DAG.

### 2.3 Event ID

Globally unique, client-generated. Format: `evt_<ULID>`.

### 2.4 Actor ID

Derived from Ed25519 public key. Format: `actor_<first 8 bytes of public key hex>`.

An actor can choose a name for others to look it up by. Events never contain names. A name is a record of its own:

```json
{"actor_id": "actor_abc...", "name": "alice", "public_key": "e8748f...", "named_at": "2026-12-28T10:00:00Z", "signature": "..."}
```

The signature is by the actor's key, over these four lines joined by `\n`: `dits actor name v1`, the actor ID, the name, and `named_at` in UTC as RFC 3339 with up to nanoseconds. Clients and servers ignore a record if the signature is invalid or the key does not match the actor ID, in every signature mode. The latest `named_at` wins. Names need not be unique; a name that several actors chose cannot be used to refer to one.

### 2.5 Node ID

Identifies a DITS instance. Format: `node_<ULID>`.

### 2.6 Artifact ID

Client-generated. Format: `art_<ULID>`.

### 2.7 Lease ID

Client-generated. Format: `lea_<ULID>`.

### 2.8 Attempt ID

Client-generated. Format: `atp_<ULID>`.

### 2.9 Review ID

Client-generated. Format: `rev_<ULID>`.

### 2.10 Handoff ID

Client-generated. Format: `hof_<ULID>`.

### 2.11 Eval ID

Client-generated. Format: `evl_<ULID>`.

### 2.11 ULID Generation

All ULIDs use a monotonic entropy source to prevent collisions at sub-millisecond creation rates. Entropy is reset if exhausted.

---

## 3. Event Model

### 3.1 Event Structure

All state changes are recorded as immutable events.

```json
{
  "id": "evt_01...",
  "work_item_id": "wrk_01...",
  "type": "work.status_set",
  "parent_event_ids": ["evt_00..."],
  "meta_version": 3,
  "actor_id": "actor_abc...",
  "timestamp": "2026-03-29T10:00:00Z",
  "payload": {"from": "open", "to": "in_progress"},
  "emitted_by": {"actor_id": "actor_abc...", "agent_id": "deploy-bot"},
  "signature": "<base64>"
}
```

### 3.2 Event Types

#### Lifecycle Events

| Type | Payload | Description |
|------|---------|-------------|
| `work.created` | `{title, body?, kind, schema_ref?}` | Creates a new work item |
| `work.title_set` | `{title}` | Updates title |
| `work.body_set` | `{body}` | Updates body |
| `work.status_set` | `{from, to}` | Changes status; must be valid for the kind's workflow |
| `work.priority_set` | `{priority}` | Changes priority |
| `work.label_added` | `{label_slug}` | Adds a label |
| `work.label_removed` | `{label_slug}` | Removes a label |
| `work.assigned` | `{assignee}` | Assigns an actor |
| `work.unassigned` | `{assignee}` | Unassigns an actor |
| `work.commented` | `{body, produced_by?}` | Adds a comment |
| `work.closed` | `{reason?}` | Closes the work item |
| `work.reopened` | `{}` | Reopens the work item |

#### Execution / Ownership Events

| Type | Payload |
|------|---------|
| `work.leased` | `{lease_id, lease_duration_secs, lease_expires_at, generation}` |
| `work.lease_released` | `{lease_id, reason}` |
| `work.lease_renewed` | `{lease_id, lease_expires_at, generation}` |
| `work.execution_started` | `{attempt_id, plan_ref?}` |
| `work.execution_completed` | `{attempt_id, summary, output_artifact_refs?}` |
| `work.execution_failed` | `{attempt_id, error, retryable, output_artifact_refs?}` |
| `work.execution_abandoned` | `{attempt_id, reason}` |

#### Checkpoint / Progress Events

| Type | Payload |
|------|---------|
| `work.checkpointed` | `{attempt_id, summary, progress, next_step?, data?}` |
| `work.progress_reported` | `{attempt_id, progress, message}` |
| `work.blocked` | `{reason, blocked_by_ref?}` |
| `work.unblocked` | `{reason}` |

#### Evidence / Observation Events

| Type | Payload |
|------|---------|
| `work.observation_recorded` | `{summary, data?, produced_by?}` |
| `work.evidence_attached` | `{artifact_id, content_hash, filename, mime_type, size_bytes, artifact_type, semantic_role, produced_by?}` |
| `work.finding_recorded` | `{statement, confidence, source?, evidence_refs?, produced_by?}` |
| `work.finding_retracted` | `{original_event_id, reason}` |

`work.evidence_attached` has the same effect as `work.artifact_added`; dits itself uses the latter for all files, with the role `evidence`.

#### Planning / Decision Events

| Type | Payload |
|------|---------|
| `work.plan_proposed` | `{plan, summary, produced_by?}` |
| `work.plan_accepted` | `{plan_event_id, comment?}` |
| `work.plan_rejected` | `{plan_event_id, reason}` |
| `work.step_added` | `{step_index, description, depends_on?}` |
| `work.decision_recorded` | `{decision, rationale, alternatives?, produced_by?}` |

`work.step_added` and `work.decision_recorded`, and `work.progress_reported` above, are reserved for other clients. They stay in the event log, but the work item doesn't show them, and dits has no command for them: use a plan, a comment and a checkpoint.

#### Handoff / Review Events

| Type | Payload |
|------|---------|
| `work.review_requested` | `{review_id, reviewer?, scope, artifact_refs?}` |
| `work.review_completed` | `{review_id, verdict, comment?, produced_by?}` |
| `work.handed_off` | `{handoff_id, from, to, context, artifact_refs?}` |
| `work.handoff_accepted` | `{handoff_id, comment?}` |
| `work.handoff_rejected` | `{handoff_id, reason}` |

#### Eval Events

| Type | Payload |
|------|---------|
| `work.eval_requested` | `{eval_id, subject_kind?, subject_ref, rubric_ref?, scope}` |
| `work.eval_completed` | `{eval_id, subject_kind?, subject_ref, rubric_ref?, summary?, metrics?, verdict, produced_by?}` |

#### Outcome Events

| Type | Payload |
|------|---------|
| `work.outcome_retained` | `{subject_kind, subject_ref, reason?, eval_ref?}` |
| `work.outcome_discarded` | `{subject_kind, subject_ref, reason?}` |

#### Relation / Artifact Events

| Type | Payload |
|------|---------|
| `work.linked` | `{relation_type, target_work_item}` |
| `work.unlinked` | `{relation_type, target_work_item}` |
| `work.artifact_added` | `{artifact_id, content_hash, filename, mime_type, size_bytes, artifact_type?, semantic_role?, produced_by?}` |
| `work.artifact_removed` | `{artifact_id}` |

### 3.3 Event Rules

- Events are **immutable** — never modified or deleted.
- Events are **append-only** — new events are always added, never replace existing ones.
- Event IDs are **globally unique** — ULID with monotonic entropy prevents collisions.
- Events MUST reference their parent events via `parent_event_ids`.
- The first event for a work item (`work.created`) has an empty parent list.
- Events MUST carry the `meta_version` of the meta config at creation time.
- Labels, statuses, and kinds referenced in payloads MUST exist at the event's `meta_version`.

### 3.4 Protocol Invariants

Three validation tiers enforce event correctness:

1. **Schema validation** — meta references (kinds, statuses, labels, priorities, artifact types, relation types)
2. **Protocol validation** — coordination invariants against current materialized state
3. **Reducer** — deterministic materialization; applies all events without rejection

Protocol invariants enforced at event creation time:

| Event | Required Precondition |
|-------|----------------------|
| `work.leased` | No active lease on the work item |
| `work.lease_released` | Active lease exists; actor is lease holder |
| `work.lease_renewed` | Active lease exists; actor is lease holder; lease ID matches; generation increases |
| `work.execution_started` | Active lease exists; actor is lease holder; no running authoritative attempt |
| `work.execution_completed/failed/abandoned` | Active attempt exists; attempt is running; actor is lease holder |
| `work.checkpointed` | Active attempt exists; actor is lease holder |
| `work.blocked` | Work item is not already blocked |
| `work.unblocked` | Work item is currently blocked |
| `work.plan_accepted/rejected` | Plan was proposed and is undecided |
| `work.handoff_accepted/rejected` | Handoff exists and is unanswered; actor is its recipient |
| `work.review_completed` | Review was requested and has no verdict |

During sync ingestion, protocol validation is advisory (log, don't reject). The reducer handles concurrent offline divergence via operational lineage resolution.

---

## 4. DAG Structure

### 4.1 Definition

Events form a directed acyclic graph (DAG) through `parent_event_ids`. Each event references zero or more parent events.

### 4.2 Heads

Heads are events that are not a parent of any other event. They represent the current tips of the DAG for a work item.

### 4.3 Causal Ordering

Events are ordered using Kahn's algorithm (topological sort):

1. Compute in-degree for each event (count of parents in the set)
2. Initialize queue with zero-in-degree events
3. Process queue; for each processed event, decrement children's in-degrees
4. When queue has multiple candidates, tiebreak by:
   - Timestamp ascending
   - Event ID lexically ascending
5. Result is a deterministic total order

### 4.4 Conflict Resolution

All clients that have the same set of events will compute the same order and thus the same materialized state. This is the core invariant.

| Field Type | Resolution |
|------------|------------|
| Scalar (title, status, priority, kind) | Last writer wins in causal order |
| Set (labels, assignees) | Add/remove operations merge |
| Append-only (comments, checkpoints, observations, findings, evals) | All preserved in order |
| By-ID (artifacts, relations) | Add/remove by unique ID |
| Flag (blocked) | Latest event wins |
| Lease lineage (lease_holder, lease_expires_at) | Authoritative lineage selection — concurrent leases resolved by causal tiebreak; losing lease superseded |
| Attempt authority (current_attempt, attempts) | An attempt belongs to the lease it was started under, and is non-authoritative only if a concurrent lease beat that one; non-authoritative attempts preserved but don't drive live state |
| Attempt numbering | Derived from authoritative execution-start ordering during materialization, not from client payloads |

---

## 5. Provenance

### 5.1 EmittedBy (Event-Level)

Who/what created and emitted the event. Attached to the Event struct. dits fills it in for every event: `agent_id` is the agent's name, if one acts, and `version` that of dits.

```json
{"actor_id": "actor_abc...", "agent_id": "deploy-bot", "version": "dits v1.2.0"}
```

### 5.2 ProducedBy (Content-Level)

Who/what produced the referenced content. Attached to the payloads of artifacts, comments, findings, observations, plans and evals.

```json
{
  "actor_id": "actor_abc...",
  "agent_id": "deploy-bot",
  "model": "example-model-1",
  "tool": "code-search",
  "prompt_ref": "sha256:...",
  "source_artifact_refs": ["sha256:..."]
}
```

dits fills in the agent's name and the model (`--model` or `DITS_MODEL`), and for artifacts the tool (`--tool`). It leaves `produced_by` out if none of these is known, as when a person acts, and for reviews, which are human judgment. It has no option for `prompt_ref` and `source_artifact_refs`; other clients can set them.

These are often the same actor, but not always. An orchestration agent may emit an event for an artifact produced by a different tool.

---

## 6. Coordination Semantics

### 6.1 Lease Model

- One active lease per work item at a time
- Leasing with an active non-expired lease fails
- Leases have expiration time and generation counter
- Can be renewed (extends expiration) or released (explicit relinquish)
- Renewals follow the kind's lease policy, checked by the client at creation time: `max_duration_sec` caps each renewal, `max_renewals` caps the number per lease (without it, or with 0, there is no limit)
- Clients renew the lease when they checkpoint, for the default duration. For kinds with `max_renewals`, they do so only once less than half that duration is left
- A renewal or release of a lease that a concurrent lease has superseded is ignored
- Generation is monotonically increasing per work item

### 6.2 Execution Attempts

- Multiple attempts per work item, numbered sequentially (1, 2, 3...)
- Each attempt has a unique AttemptID and number
- Clients begin an attempt when they lease an item, unless they continue one of their own that was interrupted or the item has a completed attempt that stands
- Giving up a lease ends its attempt with `execution_abandoned` if it has no checkpoint; with one, the attempt stays, for someone to carry on
- Checkpoints recorded against current attempt
- Attempt ends with: `execution_completed`, `execution_failed`, or `execution_abandoned`
- Completing an attempt does not change the item's status, but the item is no longer ready while that result stands. A `fail`/`partial` eval or a discard of that attempt or its output, a `request_changes`/`reject` review, a `work.reopened`, or a `work.status_set` clears it; a later `pass`, `approve` or retain restores it. Discarding one artifact after another was retained is candidate selection and does not clear it.
- If the last attempt to finish failed with `retryable` false, the item is not ready until a `work.reopened` or `work.status_set`, or until a later attempt completes or fails with `retryable` true.

### 6.3 Blocked / Unblocked

Simple flag — latest event wins. `work.blocked` sets blocked with reason, `work.unblocked` clears it.

### 6.4 Status Independence

Operational state (lease, attempt, blocked) is independent of workflow status. A work item can be `status=in_progress`, `leased=true`, `attempts=3`, `blocked=true` simultaneously.

### 6.5 Operational Lineage

When concurrent lease lineages exist (e.g., two offline agents both lease the same work item), the reducer deterministically selects one as authoritative via causal ordering tiebreaks. Events on losing lineages are preserved in history but marked as non-authoritative, also after the leases end. A lease taken later, by someone who knew of the earlier one, changes nothing about attempts under the earlier one. Attempt numbers are derived from authoritative execution-start events during materialization, not trusted from client payloads.

### 6.6 Eval vs Review

Eval is machine-performed assessment. Review is human-performed assessment. Evals are rubric/metric-driven for autonomous control loops (plan, execute, eval, retry). Reviews are human judgments for governance and approval gates. Both are first-class coordination activities.

A request for either is part of the work item until its verdict takes its place. It appears in the inbox of everyone but the actor who made it, and completing an attempt doesn't close an item while one is pending.

---

## 7. Meta Configuration

### 7.1 Structure

```json
{
  "version": 3,
  "project_key": "PROJ",
  "work_kinds": [{"slug": "task", "name": "Task", "workflow_slug": "default"}],
  "workflows": [{"slug": "default", "statuses": [...], "transitions": [...]}],
  "priorities": ["low", "medium", "high", "critical"],
  "labels": [{"slug": "bug", "name": "Bug", "color": "#ff0000"}],
  "artifact_types": [{"slug": "log", "name": "Log"}],
  "evidence_types": [{"slug": "observation", "name": "Observation"}],
  "relation_types": [{"slug": "blocks", "name": "Blocks", "inverse": "blocked_by"}],
  "lease_policies": [{"work_kind_slug": "execution", "default_duration_sec": 1800, "max_duration_sec": 3600, "max_renewals": 10}],
  "review_policies": []
}
```

### 7.2 Default Workflows

Three workflows ship by default:

- **default** — open, in_progress, closed
- **execution** — pending, active, completed, failed
- **review** — pending_review, in_review, approved, changes_requested, rejected

### 7.3 Versioning Rules

- Meta version is monotonically increasing.
- Every mutation increments the version.
- Local updates use optimistic concurrency: `SaveMetaIfVersion` checks current_version == expected_version.
- Sync resolves by highest version wins.

### 7.4 Validation

Events are validated against meta at creation time:

- `work.created`: `kind` must exist in `work_kinds`
- `work.status_set`: `to` status must be in the workflow of the item's kind, and its transitions must allow the move. A workflow without transitions allows any move, as does an item whose current status isn't in its workflow
- `work.created` / `work.reopened`: items start in the first open-category status of their workflow, carried as `status` in the payload (absent means `open`)
- `work.closed`: allowed for every kind; if the workflow lists `closed`, its transitions apply
- `work.label_added`: `label_slug` must exist in `labels`
- `work.priority_set`: `priority` must exist in `priorities`
- `work.artifact_added` / `work.evidence_attached`: `artifact_type` must exist (if non-empty)
- `work.linked` / `work.unlinked`: `relation_type` must exist in `relation_types`

### 7.5 Review Policies

`review_policies` sets `required_reviews` per work kind; kinds without a policy need none. An item can't be closed, by `work.closed` or by setting the status to `closed`, until that many different actors approve it. What counts is each actor's latest verdict, if it is `approve` and isn't stale: a verdict goes stale when another attempt completes or the item is reopened. Actors who ran an attempt on the item can't approve it.

Clients check this when they create the event. As with other protocol rules, the server doesn't reject a synced `work.closed` that lacks approvals, such as one from an older client.

---

## 8. Synchronization Protocol

### 8.1 Endpoint

```
POST /api/v1/sync
```

### 8.2 Request

```json
{
  "node_id": "node_01...",
  "project_key": "PROJ",
  "heads": ["evt_01...", "evt_02..."],
  "events": [],
  "meta_version": 3,
  "meta": null,
  "actor_id": "actor_abc...",
  "public_key": "e8748f...",
  "actor_names": []
}
```

### 8.3 Response

```json
{
  "actor_names": [],
  "events": [],
  "shared_ids": {"wrk_01...": "PROJ-42"},
  "heads": ["evt_03...", "evt_04..."],
  "meta": null
}
```

### 8.4 Algorithm

**Server (HandleSync):**
1. Register actor (store public key)
2. Verify signatures (see 10.3)
3. Ingest client events (`INSERT OR IGNORE`)
4. Accept client meta if version > server version
5. Rematerialize affected work items
6. Allocate shared IDs to new work items, in creation order
7. Compute events client is missing (BFS from server heads, stop at client heads)
8. Include shared IDs for all work items
9. Store client heads as remote state
10. Return response with meta if server version > client version

**Client (ApplySync):**
1. Ingest server events
2. Rematerialize affected work items
3. Adopt server shared IDs, replacing provisional local ones; renumber any unsynced item whose ID the server gave to another
4. Update meta if server version > local version
5. Store server heads

### 8.5 Short Requests

Heads, shared IDs and names grow with the project, so they aren't sent with every sync. After a sync both sides remember the server's heads, and the response's `state` is a digest of them. The client's next request can then set `agreed`, with digests of those heads and of the shared IDs and names it has, and leave out of `heads` and `actor_names` what the server knows.

The response repeats the digest in `since`. Its `heads` are the new ones only, `heads_removed` those that are no longer heads, and shared IDs and names that the client has are left out. If the server remembers something else, for example because its last response was lost, it changes nothing and answers with `forgotten: true` and all its heads; the client then sends a full request. A request without `agreed` always gets a full response.

### 8.6 Idempotency

Events use `INSERT OR IGNORE` on primary key (event ID). Duplicate events from retries are silently dropped. Sync is safe to retry.

---

### 8.7 Claims

```
POST /api/v1/claim
```

Asks the server for a lease. The request has `project_key`, `node_id`, `actor_id`, `public_key`, `actor_names` as in a sync, and `events`: a `work.leased` event, which a `work.execution_abandoned` event may precede. They must follow each other, and the first one's parents must be exactly the server's heads for the work item.

| Status | Meaning |
|--------|---------|
| 200 | Granted: the server has stored the events, and the client stores them too |
| 409 | The client does not know the item's latest changes; it syncs and tries again |
| 403 | Refused: the item is leased, or the events are not acceptable |

A refused claim stores no events. The parents' condition makes a granted lease follow everything the server knew, so no earlier lease can win over it. One made without the server still can.

## 9. Artifacts

### 9.1 Principles

- Artifact **metadata** is recorded as work item events.
- Artifact **bytes** are stored in a separate content-addressed blob store.
- Artifacts have types (`log`, `patch`, `screenshot`, `report`, etc.) and semantic roles (`evidence`, `proposal`, `final_output`, etc.).
- Artifacts carry optional `produced_by` provenance.
- Removing an artifact removes the reference, not the blob.

### 9.2 Content Addressing

Blobs are keyed by `sha256:<hex>`. Storage path: `<root>/<first2>/<next2>/<full_hash>`.

Properties: deduplication, integrity verification, atomic writes (temp file + rename).

### 9.3 Size Limit

Maximum blob size: 50MB. Enforced at upload time.

### 9.4 Blob Sync

After event sync:
1. Check which pushed hashes the server is missing (`POST /api/v1/blobs/check`)
2. Upload missing blobs (`PUT /api/v1/blobs/{hash}`)
3. Download blobs from pulled events (`GET /api/v1/blobs/{hash}`)

---

## 10. Signatures

### 10.1 Algorithm

Ed25519. Keypair generated on `dits init`.

### 10.2 What Is Signed

A signature is the byte `2` followed by the 64-byte Ed25519 signature of `dits event v2\n` and then the canonical JSON of the event: all fields except `signature`, and the `project_key`. `emitted_by` is included if present. Canonical means sorted keys at every level, no extra whitespace, `<`, `>` and `&` escaped as `\u003c`, `\u003e` and `\u0026`, and numbers as written; an object can't have the same key twice. `parent_event_ids` is sorted and never null. The timestamp is formatted as `2006-01-02T15:04:05.999999999Z`, without trailing zeros.

Signatures of 64 bytes, from earlier versions, are still accepted. They don't cover the project, so an old event could be copied to another project in which the same key is used, and they depend on the exact text of the payload.

Versions of dits that only know those can't verify new signatures. Update the server first, then all clients.

### 10.3 Verification

Set by the server's `--signature-mode`:

- **warn**: signatures that can't be verified are logged; events are accepted.
- **reject** (default): a push fails as a whole if any new event is unsigned, has an invalid signature, or comes from an actor whose key isn't known. Clients send the keys of the actors whose events they push; a key counts only for the actor ID derived from it.
- **ignore**: signatures aren't checked.

Clients verify what they pull, with the keys the server sends along. A wrong signature fails the pull as a whole, unless the user accepts it; unsigned events and unknown keys are reported.

### 10.4 Server Access

A server can be given one shared access token. All endpoints except health then require `Authorization: Bearer <token>`. A browser signs in with the same token and gets a cookie that opens the server's pages, for reading only; the API endpoints don't accept it. The token controls who can reach the server; it doesn't identify actors, which is what signatures are for.

### 10.5 Actor Registry

Clients send `actor_id` and `public_key` in sync requests, and `actor_keys` for the other actors whose events they push. Both sides store them in the `actors` table.

The first key registered for an actor can't be replaced. The one exception: a key that the actor ID wasn't derived from gives way to the key it was derived from. In reject mode only the latter can be registered, and a sync that presents another key fails.

---

## 11. Private Overlay

### 11.1 Principle

Overlay data is local-only and never synced.

### 11.2 Types

| Type | Storage | Description |
|------|---------|-------------|
| Annotations | Key-value pairs per work item | Personal notes, custom metadata |
| Private labels | String set per work item | Personal categorization |

### 11.3 Isolation

Each client maintains its own overlay. Syncing does not transfer overlay data.

---

## 12. Storage

### 12.1 Client

SQLite database at `.dits/dits.db`. Blob store at `.dits/blobs/`.

### 12.2 Server

SQLite database (configurable path). Blob store (configurable directory).

### 12.3 Schema

Eleven incremental migrations:

| # | Tables |
|---|--------|
| 001 | events, event_parents, dag_heads, work_items, work_item_labels, work_item_assignees, work_item_comments, shared_id_counter, meta_config |
| 002 | sync_remotes, sync_remote_heads |
| 003 | work_item_artifacts |
| 004 | actors |
| 005 | overlay_annotations, overlay_labels |
| 006 | work_item_relations |
| 007 | work_item_checkpoints, work_item_observations, work_item_findings, work_item_attempts |
| 008 | work_item_evals |
| 009 | work_item_outcomes |
| 010 | actor_names |
| 011 | (an index on work_item_comments) |

---

## 13. Design Principles

1. **Identity is not presentation** — canonical IDs are stable, shared IDs are for humans
2. **History is immutable** — events are never modified or deleted
3. **Schema is versioned** — meta changes are tracked and validated
4. **DAG defines truth** — causal order determines state, not timestamps
5. **Time is for humans** — timestamps aid display, not correctness
6. **Authority is minimal** — server coordinates IDs and meta, clients own their history
7. **Blobs are separate** — metadata in events, bytes in content-addressed store
8. **Signatures are pervasive** — every event is signed at creation
9. **Privacy is explicit** — overlay data stays local
10. **Operational state is independent** — lease, attempt, and blocked state do not imply workflow status
11. **Provenance is two-layered** — EmittedBy (event producer) is distinct from ProducedBy (content producer)
12. **Coordination is event-sourced** — leases, attempts, and findings are derived from events, not stored separately
13. **Operational conflict resolution** — concurrent lease lineages resolved deterministically; losing lineage preserved as non-authoritative history
14. **Eval is machine judgment, review is human judgment** — evals for autonomous loops, reviews for governance gates

---

## 14. Implementation Status

### Implemented

- Three-tier validation: schema (ValidateEvent), protocol (ValidateProtocol), reducer (deterministic materialization)
- Lease-gated execution: active lease required to start/checkpoint/complete/fail attempts
- Actor authority: only lease holder may perform coordination operations
- Lease generation monotonicity: renewal requires strictly increasing generation
- Operational lineage resolution: concurrent lease branches resolved deterministically; losing lineage preserved as non-authoritative
- Derived attempt numbering: canonical numbers computed during materialization, not from client payloads
- Incremental advisory batch validation during sync: events validated against incrementally simulated state
- Configurable signature enforcement: warn, reject, or ignore modes
- Lease expiry at query time: expired leases treated as released for readiness queries
- Centralized readiness contract: `IsReady(wi, openStatuses)` derives actionability from coordination state
- Reference integrity: finding retraction and outcome retention/discard validated against materialized state

### Future / Reserved

- Event-level reference integrity for plans, reviews, handoffs, and evals (requires event DAG lookups, not just materialized state)
- Full lease lineage identity tracking (lease branches as durable objects with ancestry)
- Policy-based readiness (kind-specific, actor-specific, dependency-aware)
- Server-side event admission policy (beyond signature verification)
