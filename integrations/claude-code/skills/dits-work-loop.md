---
name: dits-work-loop
description: Canonical DITS work loop for an agent claiming ready work. TRIGGER when the user says "pick up DITS work", "work the queue", "claim a DITS task", or points you at a specific work item ID.
---

# DITS work loop

Use this loop whenever you are asked to pick up, work, or drive a DITS
work item to completion. Every step maps to a single MCP tool call.

## The loop

1. **Discover work.** `dits_work_inbox` shows what is waiting on you:
   answer that first. Then `dits_work_list ready=true` lists what can be
   picked up, most important first. Optionally filter by `kind` (e.g. `execution`).
   Use `dits_work_show` to read the full state of a candidate before
   committing.
2. **Claim it.** `dits_work_lease id=<ID>`. The returned `lease_id`
   proves you hold the item. If lease acquisition fails (someone else
   got it first), go back to step 1. This also begins an attempt, or
   continues your own if it was interrupted.
   To work through the queue, let DITS choose:
   `dits_work_lease next=true wait=true` leases the most important item
   that is free. If none is, it waits up to 45 seconds. If the result says
   `leased: false`, call it again to go on waiting, and don't sleep or poll.
   Stop when it says `all_done: true`.
3. **Work in chunks.** After each meaningful chunk of progress call
   `dits_work_checkpoint id=<ID> summary="..." progress=0.25` (or
   whatever fraction). Checkpoints are what a resuming agent reads to
   pick up where you left off.
   Leases expire (after 30 minutes by default). Checkpoints renew yours. If
   you won't checkpoint for a while, such as during a long build or test
   run, first call `dits_work_lease id=<ID> action=renew` with a
   `duration_secs` that covers it. If the lease has expired, lease the
   item again; if someone else now holds it, stop working on it.
4. **Attach artifacts.** Any file you produce (logs, diffs, reports)
   should go through `dits_work_attach id=<ID> path=<local-path>`.
5. **Close out the attempt.**
   - On success, once the result is checked and in place (such as merged):
     `dits_work_complete id=<ID> summary="..."`. This also closes the item,
     unless it needs approval. Add `keep_open=true` if it needs grading.
   - On failure: `dits_work_fail id=<ID> error="..." retryable=true`.
     Use `retryable=false` only if another attempt can't succeed: the item
     then leaves the ready queue until someone reopens it.
6. **Eval (if applicable).** For work that needs grading, call
   `dits_work_ask id=<ID> kind=eval text="what to judge"
   subject_kind=attempt subject=<attempt_id>` and stop. A judge agent (see
   `dits-eval-judge`) will complete it.
7. **Release the lease if you failed.** Completing or closing releases
   it; after a failure, `dits_work_lease id=<ID> action=release` lets others
   act on the item. Completed work returns to the ready queue only if
   it is judged `fail`/`partial`, discarded, or reopened.

## Failure / retry branch

If `dits_work_fail` was called with `retryable=true`, begin again
with `dits_work_start`, under a new attempt ID — *without*
releasing the lease. This mirrors the "Autonomous Retry Loop" pattern
from `docs/use-cases.md`. After a fixed number of failed attempts,
escalate with `dits_work_block` and a human-readable reason.

## Worked example

```
# Find ready execution work
dits_work_list(ready=true, kind="execution")
# -> [{"SharedID": "PROJ-42", "Title": "rebuild index", "Ready": true, ...}]

dits_work_lease(id="PROJ-42")
# ... do work ...
dits_work_checkpoint(id="PROJ-42", summary="built shard 1/4", progress=0.25)
# ... more work ...
dits_work_attach(id="PROJ-42", path="/tmp/index-report.json")
dits_work_complete(id="PROJ-42", summary="index rebuilt, 4 shards")
# closes the item and releases the lease
```
