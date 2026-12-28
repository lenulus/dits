package workops_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/project"
	"github.com/lenulus/dits/internal/store"
	"github.com/lenulus/dits/internal/workops"
)

// newTestOps initializes a fresh DITS project in a temp dir and returns a
// WorkOps bound to it. The caller does not need to defer Shutdown — the
// temp dir is cleaned by t.TempDir.
func newTestOps(t *testing.T) *workops.WorkOps {
	t.Helper()
	root := t.TempDir()
	proj, err := project.Init(root, "WTEST")
	if err != nil {
		t.Fatalf("project.Init: %v", err)
	}
	w := &workops.WorkOps{Proj: proj}
	t.Cleanup(func() { _ = w.Shutdown() })
	return w
}

// TestWorkLoop drives the canonical execution loop directly against
// WorkOps: create → lease → start → checkpoint → complete → release.
// This is the load-bearing path the CLI shims and the MCP tools both
// delegate to; testing it here pins the behavior independently of either
// frontend, so a third frontend (TUI, web) can rely on the same contract.
func TestWorkLoop(t *testing.T) {
	ctx := context.Background()
	w := newTestOps(t)

	// Create.
	created, err := w.CreateWorkItem(ctx, "task", "loop test", "body text", []string{})
	if err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}
	if created.WorkItem == nil {
		t.Fatalf("CreateWorkItem returned nil work item")
	}
	if !strings.HasPrefix(string(created.SharedID), "WTEST-") {
		t.Fatalf("expected shared ID prefixed WTEST-, got %q", created.SharedID)
	}
	if created.WorkItem.Title != "loop test" {
		t.Fatalf("title round-trip failed: %q", created.WorkItem.Title)
	}
	id := created.WorkItem.ID

	// Lease.
	leased, err := w.Lease(ctx, id, false)
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if leased.WorkItem.LeaseHolder == nil {
		t.Fatalf("lease holder not set after Lease")
	}
	if *leased.WorkItem.LeaseHolder != w.ActorID() {
		t.Fatalf("lease holder mismatch: got %s want %s", *leased.WorkItem.LeaseHolder, w.ActorID())
	}

	// Lease conflict — second lease against the same item must error.
	if _, err := w.Lease(ctx, id, false); err == nil {
		t.Fatalf("expected error on double-lease, got nil")
	}

	// Start.
	started, err := w.Start(ctx, id)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if started.AttemptID == "" {
		t.Fatalf("Start returned empty attempt ID")
	}
	if started.WorkItem.CurrentAttempt == nil || *started.WorkItem.CurrentAttempt != started.AttemptID {
		t.Fatalf("CurrentAttempt not updated after Start")
	}

	// Checkpoint twice.
	if _, err := w.Checkpoint(ctx, id, "halfway", 0.5); err != nil {
		t.Fatalf("Checkpoint(0.5): %v", err)
	}
	cp, err := w.Checkpoint(ctx, id, "almost there", 0.9)
	if err != nil {
		t.Fatalf("Checkpoint(0.9): %v", err)
	}
	if len(cp.Checkpoints) != 2 {
		t.Fatalf("expected 2 checkpoints, got %d", len(cp.Checkpoints))
	}

	// Complete.
	completed, err := w.Complete(ctx, id, "done", true)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(completed.WorkItem.Attempts) != 1 {
		t.Fatalf("expected 1 attempt recorded, got %d", len(completed.WorkItem.Attempts))
	}

	// Release lease.
	released, err := w.LeaseRelease(ctx, id, "wrapped up")
	if err != nil {
		t.Fatalf("LeaseRelease: %v", err)
	}
	if released.LeaseHolder != nil {
		t.Fatalf("lease holder still set after release")
	}

	// Re-lease must now succeed (nothing holding it).
	if _, err := w.Lease(ctx, id, false); err != nil {
		t.Fatalf("re-Lease after release: %v", err)
	}

	// Event log records the full sequence.
	events, err := w.GetEvents(ctx, id)
	if err != nil {
		t.Fatalf("GetEvents: %v", err)
	}
	// 1 create + 1 lease + 1 start + 2 checkpoints + 1 complete + 1 release + 1 re-lease = 8.
	if len(events) < 8 {
		t.Fatalf("expected at least 8 events in the log, got %d", len(events))
	}
}

// TestCreateValidation pins the input contracts the CLI used to enforce
// inline. These now live in CreateWorkItem itself.
func TestCreateValidation(t *testing.T) {
	ctx := context.Background()
	w := newTestOps(t)

	if _, err := w.CreateWorkItem(ctx, "task", "", "", nil); err == nil {
		t.Fatalf("expected error for empty title")
	}

	// Empty kind defaults to "task" rather than erroring.
	res, err := w.CreateWorkItem(ctx, "", "kind defaults", "", nil)
	if err != nil {
		t.Fatalf("CreateWorkItem(empty kind): %v", err)
	}
	if res.WorkItem.Kind != "task" {
		t.Fatalf("expected kind to default to task, got %q", res.WorkItem.Kind)
	}
}

// TestResolveAndList exercises the lookup paths used by every CLI/MCP
// command that takes a work-item reference: by full ID, by shared ID,
// and the not-found case.
func TestResolveAndList(t *testing.T) {
	ctx := context.Background()
	w := newTestOps(t)

	a, err := w.CreateWorkItem(ctx, "task", "first", "", nil)
	if err != nil {
		t.Fatalf("create first: %v", err)
	}
	b, err := w.CreateWorkItem(ctx, "task", "second", "", nil)
	if err != nil {
		t.Fatalf("create second: %v", err)
	}

	// Resolve by canonical ID.
	got, err := w.ResolveWorkItem(ctx, string(a.WorkItem.ID))
	if err != nil || got.ID != a.WorkItem.ID {
		t.Fatalf("resolve by ID: got=%v err=%v", got, err)
	}

	// Resolve by shared ID.
	got, err = w.ResolveWorkItem(ctx, string(b.SharedID))
	if err != nil || got.ID != b.WorkItem.ID {
		t.Fatalf("resolve by shared ID: got=%v err=%v", got, err)
	}

	// Not found.
	if _, err := w.ResolveWorkItem(ctx, "wrk_doesnotexist"); err == nil {
		t.Fatalf("expected not-found error for unknown ID")
	}

	// List returns both.
	items, err := w.ListWorkItems(ctx, store.WorkItemFilter{}, false)
	if err != nil {
		t.Fatalf("ListWorkItems: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
}

// TestAttach round-trips a real file through the blob store + artifact
// event so we know the path that backs dits_work_attach actually writes
// content and surfaces it on the work item.
func TestAttach(t *testing.T) {
	ctx := context.Background()
	w := newTestOps(t)

	created, err := w.CreateWorkItem(ctx, "task", "with file", "", nil)
	if err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}

	tmp := filepath.Join(t.TempDir(), "evidence.txt")
	const payload = "hello workops"
	if err := os.WriteFile(tmp, []byte(payload), 0o644); err != nil {
		t.Fatalf("write tmp: %v", err)
	}

	att, err := w.Attach(ctx, created.WorkItem.ID, tmp, workops.AttachOptions{})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if att.SizeBytes != int64(len(payload)) {
		t.Fatalf("size mismatch: got %d want %d", att.SizeBytes, len(payload))
	}
	if att.Filename != "evidence.txt" {
		t.Fatalf("filename mismatch: %q", att.Filename)
	}
	if len(att.WorkItem.Artifacts) != 1 {
		t.Fatalf("expected 1 artifact on work item, got %d", len(att.WorkItem.Artifacts))
	}

	// Blob store should now hold the content under the returned hash.
	has, err := w.Proj.Blobs.Has(ctx, att.Hash)
	if err != nil {
		t.Fatalf("Blobs.Has: %v", err)
	}
	if !has {
		t.Fatalf("blob %s missing from store after Attach", att.Hash)
	}
}

// TestBlockUnblock pins the block/unblock branch separately from the
// main loop because it gates ready-queue filtering in the work-loop
// skill.
func TestBlockUnblock(t *testing.T) {
	ctx := context.Background()
	w := newTestOps(t)

	created, err := w.CreateWorkItem(ctx, "task", "blockable", "", nil)
	if err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}
	id := created.WorkItem.ID

	wi, err := w.Block(ctx, id, "waiting on infra")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	if !wi.Blocked {
		t.Fatalf("expected work item to be blocked")
	}

	wi, err = w.Unblock(ctx, id, "infra back")
	if err != nil {
		t.Fatalf("Unblock: %v", err)
	}
	if wi.Blocked {
		t.Fatalf("expected work item to be unblocked")
	}
}

func TestLeaseRenew(t *testing.T) {
	ctx := context.Background()
	w := newTestOps(t)
	created, err := w.CreateWorkItem(ctx, "execution", "long job", "", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := created.WorkItem.ID

	wantErr := func(res *workops.LeaseResult, err error, substr string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), substr) {
			t.Fatalf("expected error containing %q, got %v (result %+v)", substr, err, res)
		}
	}

	res, err := w.LeaseRenew(ctx, id, 0)
	wantErr(res, err, "no active lease")

	leased, err := w.Lease(ctx, id, false)
	if err != nil {
		t.Fatalf("lease: %v", err)
	}

	// The execution policy allows at most 3600s per renewal.
	res, err = w.LeaseRenew(ctx, id, 3601)
	wantErr(res, err, "exceeds")
	res, err = w.LeaseRenew(ctx, id, -1)
	wantErr(res, err, "positive")

	res, err = w.LeaseRenew(ctx, id, 2400)
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if res.LeaseID != leased.LeaseID {
		t.Errorf("renewal changed the lease ID: %s -> %s", leased.LeaseID, res.LeaseID)
	}
	if left := time.Until(res.LeaseExpiresAt); left < 39*time.Minute || left > 40*time.Minute {
		t.Errorf("expected about 40m left, got %s", left)
	}
	stored, err := w.Proj.DB.GetWorkItem(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !stored.LeaseExpiresAt.Equal(res.LeaseExpiresAt) || stored.LeaseGeneration != 2 {
		t.Errorf("renewal not stored: expires %v, generation %d", stored.LeaseExpiresAt, stored.LeaseGeneration)
	}

	// A shorter renewal neither shortens the lease nor uses one up.
	short, err := w.LeaseRenew(ctx, id, 0)
	if err != nil {
		t.Fatalf("short renew: %v", err)
	}
	if !short.LeaseExpiresAt.Equal(res.LeaseExpiresAt) || short.WorkItem.LeaseGeneration != 2 {
		t.Errorf("shorter renewal changed the lease: %+v", short)
	}

	// The policy allows 10 renewals; one is used.
	for i := 2; i <= 10; i++ {
		if _, err := w.LeaseRenew(ctx, id, 2400+i); err != nil {
			t.Fatalf("renewal %d: %v", i, err)
		}
	}
	res, err = w.LeaseRenew(ctx, id, 3600)
	wantErr(res, err, "maximum")

	// Another actor cannot renew it.
	me := w.Proj.Config.ActorID
	w.Proj.Config.ActorID = "actor_other"
	res, err = w.LeaseRenew(ctx, id, 3600)
	wantErr(res, err, "held by")
	w.Proj.Config.ActorID = me

	// A fresh lease starts a new allowance.
	if _, err := w.LeaseRelease(ctx, id, ""); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := w.Lease(ctx, id, false); err != nil {
		t.Fatalf("re-lease: %v", err)
	}
	if _, err := w.LeaseRenew(ctx, id, 2400); err != nil {
		t.Fatalf("renew after re-lease: %v", err)
	}
}

// An expired lease can't be renewed, but its former holder can lease again and
// carry on with the same attempt.
func TestLeaseRenew_Expired(t *testing.T) {
	ctx := context.Background()
	w := newTestOps(t)
	meta, err := w.LoadMeta(ctx)
	if err != nil {
		t.Fatalf("meta: %v", err)
	}
	meta.LeasePolicies[0].DefaultDurationSec = 1
	meta.Version++
	if err := w.Proj.DB.SaveMeta(ctx, meta); err != nil {
		t.Fatalf("save meta: %v", err)
	}
	created, err := w.CreateWorkItem(ctx, "execution", "x", "", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := created.WorkItem.ID
	if _, err := w.Lease(ctx, id, false); err != nil {
		t.Fatalf("lease: %v", err)
	}
	if _, err := w.Start(ctx, id); err != nil {
		t.Fatalf("start: %v", err)
	}
	time.Sleep(1100 * time.Millisecond)
	if _, err := w.LeaseRenew(ctx, id, 60); err == nil || !strings.Contains(err.Error(), "no active lease") {
		t.Fatalf("expected expired-lease error, got %v", err)
	}
	if _, err := w.Lease(ctx, id, false); err != nil {
		t.Fatalf("re-lease: %v", err)
	}
	if _, err := w.LeaseRenew(ctx, id, 60); err != nil {
		t.Fatalf("renew: %v", err)
	}
	if _, err := w.Complete(ctx, id, "done", true); err != nil {
		t.Fatalf("complete: %v", err)
	}
}

func TestPlanHandoffReviewDecisions(t *testing.T) {
	ctx := context.Background()
	w := newTestOps(t)
	me := w.ActorID()
	created, err := w.CreateWorkItem(ctx, "task", "x", "", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := created.WorkItem.ID
	must := func(wi *domain.WorkItem, err error) *domain.WorkItem {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		stored, err := w.Proj.DB.GetWorkItem(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	fails := func(want string) func(*domain.WorkItem, error) {
		return func(_ *domain.WorkItem, err error) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("expected error containing %q, got %v", want, err)
			}
		}
	}

	// Plans.
	fails("no pending plan")(w.DecidePlan(ctx, id, "", true, ""))
	must(w.Plan(ctx, id, "A", "do A"))
	wi := must(w.Plan(ctx, id, "B", "do B"))
	fails("2 pending plans")(w.DecidePlan(ctx, id, "", true, ""))
	fails("reason is required")(w.DecidePlan(ctx, id, wi.Plans[0].EventID, false, ""))
	must(w.DecidePlan(ctx, id, wi.Plans[0].EventID, false, "too slow"))
	wi = must(w.DecidePlan(ctx, id, "", true, "go"))
	if wi.Plans[0].Status != "rejected" || wi.Plans[0].Comment != "too slow" || wi.Plans[1].Status != "accepted" || wi.Plans[1].DecidedBy != me {
		t.Errorf("plans: %+v", wi.Plans)
	}
	fails("already accepted")(w.DecidePlan(ctx, id, wi.Plans[1].EventID, false, "no"))
	fails("not found")(w.DecidePlan(ctx, id, "evt_missing", true, ""))

	// Handoffs: only the recipient may answer.
	if _, err := w.Handoff(ctx, id, "actor_bob", "please finish"); err != nil {
		t.Fatal(err)
	}
	wi = must(nil, nil)
	fails("no pending handoff to you")(w.DecideHandoff(ctx, id, "", true, ""))
	fails("addressed to actor_bob")(w.DecideHandoff(ctx, id, wi.Handoffs[0].ID, true, ""))
	w.Proj.Config.ActorID = "actor_bob"
	wi = must(w.DecideHandoff(ctx, id, "", true, "mine"))
	if h := wi.Handoffs[0]; h.Status != "accepted" || h.From != me || h.Comment != "mine" {
		t.Errorf("handoff: %+v", h)
	}
	fails("already accepted")(w.DecideHandoff(ctx, id, wi.Handoffs[0].ID, false, "no"))
	w.Proj.Config.ActorID = me

	// Reviews decide whether completed work stands.
	finish := func() {
		t.Helper()
		if _, err := w.Lease(ctx, id, false); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Start(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Complete(ctx, id, "", true); err != nil {
			t.Fatal(err)
		}
		must(w.LeaseRelease(ctx, id, ""))
	}
	finish()
	if _, err := w.Review(ctx, id, "quality"); err != nil {
		t.Fatal(err)
	}
	fails("unknown verdict")(w.ReviewComplete(ctx, id, "", "fine", ""))
	wi = must(w.ReviewComplete(ctx, id, "", "request_changes", "typo"))
	if wi.CompletedAttempt != nil || wi.Reviews[0].Verdict != "request_changes" {
		t.Errorf("request_changes should send the work back: %+v", wi.Reviews)
	}
	finish()
	if _, err := w.Review(ctx, id, "again"); err != nil {
		t.Fatal(err)
	}
	wi = must(w.ReviewComplete(ctx, id, "", "approve", ""))
	if wi.CompletedAttempt == nil || !wi.Reviews[0].Stale || wi.Reviews[1].Stale {
		t.Errorf("after approval: completed %v, reviews %+v", wi.CompletedAttempt, wi.Reviews)
	}
	fails("already complete")(w.ReviewComplete(ctx, id, wi.Reviews[1].ID, "reject", ""))
	if wi = must(w.Reopen(ctx, id)); !wi.Reviews[1].Stale {
		t.Error("reopening should make the approval stale")
	}
}

func TestStatusRules(t *testing.T) {
	ctx := context.Background()
	w := newTestOps(t)
	create := func(kind string) *domain.WorkItem {
		t.Helper()
		res, err := w.CreateWorkItem(ctx, kind, "x", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.WorkItem
	}
	wantErr := func(err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected error containing %q, got %v", want, err)
		}
	}

	// Each kind starts in, and is limited to, its own workflow's statuses.
	task, exec := create("task"), create("execution")
	if task.Status != "open" || exec.Status != "pending" {
		t.Errorf("initial statuses: task %q, execution %q", task.Status, exec.Status)
	}
	_, err := w.SetStatus(ctx, task.ID, "open", "completed")
	wantErr(err, "not valid for kind")
	_, err = w.SetStatus(ctx, exec.ID, "pending", "in_progress")
	wantErr(err, "not valid for kind")
	if _, err := w.SetStatus(ctx, exec.ID, "pending", "active"); err != nil {
		t.Fatal(err)
	}

	// Any kind can be closed, and reopening restores its initial status.
	if _, err := w.Close(ctx, exec.ID); err != nil {
		t.Fatal(err)
	}
	wi, err := w.Reopen(ctx, exec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if wi.Status != "pending" {
		t.Errorf("reopened execution has status %q", wi.Status)
	}

	// An execution item from before the rules has status "open". It can move on.
	legacy := domain.Event{
		ID: domain.NewEventID(), WorkItemID: domain.NewWorkItemID(), Type: domain.EventWorkCreated,
		ActorID: w.ActorID(), Timestamp: time.Now().UTC(),
		Payload: domain.MustMarshalPayload(domain.WorkCreatedPayload{Title: "old", Kind: "execution"}),
	}
	if wi, err = w.AppendAndMaterialize(ctx, legacy.WorkItemID, legacy); err != nil || wi.Status != "open" {
		t.Fatalf("legacy item: %+v, %v", wi, err)
	}

	// Restrict the workflows: transitions now apply to status changes and close.
	meta, err := w.LoadMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	meta.Workflows[0].Transitions = []domain.Transition{{From: "open", To: "in_progress"}, {From: "in_progress", To: "closed"}}
	meta.Workflows[1].Transitions = []domain.Transition{{From: "pending", To: "active"}}
	meta.Version++
	if err := w.Proj.DB.SaveMeta(ctx, meta); err != nil {
		t.Fatal(err)
	}
	_, err = w.Close(ctx, task.ID)
	wantErr(err, "does not allow open -> closed")
	_, err = w.SetStatus(ctx, task.ID, "open", "closed")
	wantErr(err, "does not allow open -> closed")
	if _, err := w.SetStatus(ctx, task.ID, "open", "in_progress"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Close(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.SetStatus(ctx, legacy.WorkItemID, "open", "completed"); err != nil {
		t.Errorf("legacy item is stuck: %v", err)
	}
}

func TestCheckpointRenewsLease(t *testing.T) {
	ctx := context.Background()
	w := newTestOps(t)
	// Execution allows two renewals, issue any number. Raising the default
	// duration makes the time left on an existing lease look short.
	setDefault := func(sec int) {
		t.Helper()
		meta, err := w.LoadMeta(ctx)
		if err != nil {
			t.Fatal(err)
		}
		meta.LeasePolicies = []domain.LeasePolicy{
			{WorkKindSlug: "execution", DefaultDurationSec: sec, MaxDurationSec: 9999, MaxRenewals: 2},
			{WorkKindSlug: "issue", DefaultDurationSec: sec, MaxDurationSec: 9999},
		}
		meta.Version++
		if err := w.Proj.DB.SaveMeta(ctx, meta); err != nil {
			t.Fatal(err)
		}
	}
	setDefault(100)

	start := func(kind string) domain.WorkItemID {
		t.Helper()
		res, err := w.CreateWorkItem(ctx, kind, "x", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Lease(ctx, res.WorkItem.ID, false); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Start(ctx, res.WorkItem.ID); err != nil {
			t.Fatal(err)
		}
		return res.WorkItem.ID
	}
	checkpoint := func(id domain.WorkItemID, wantGeneration uint64) *domain.WorkItem {
		t.Helper()
		wi, err := w.Checkpoint(ctx, id, "progress", 0.5)
		if err != nil {
			t.Fatal(err)
		}
		if wi.LeaseGeneration != wantGeneration {
			t.Fatalf("lease generation %d, want %d", wi.LeaseGeneration, wantGeneration)
		}
		return wi
	}
	unlimited := start("issue")
	checkpoint(unlimited, 2)
	checkpoint(unlimited, 3)

	limited := start("execution")
	checkpoint(limited, 1) // plenty of time left: saves the renewal
	setDefault(300)
	if wi := checkpoint(limited, 2); time.Until(*wi.LeaseExpiresAt) < 290*time.Second {
		t.Errorf("lease not extended: expires %s", wi.LeaseExpiresAt)
	}
	setDefault(900)
	checkpoint(limited, 3)
	setDefault(2700)
	if wi := checkpoint(limited, 3); len(wi.Checkpoints) != 4 {
		t.Errorf("checkpoint lost when no renewals remain: %d", len(wi.Checkpoints))
	}
}

func TestRequiredReviews(t *testing.T) {
	ctx := context.Background()
	w := newTestOps(t)
	worker := w.ActorID()
	meta, err := w.LoadMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := meta.SetRequiredReviews("nope", 1); err == nil {
		t.Error("policy for an unknown kind accepted")
	}
	if err := meta.SetRequiredReviews("task", 2); err != nil {
		t.Fatal(err)
	}
	if err := w.Proj.DB.SaveMeta(ctx, meta); err != nil {
		t.Fatal(err)
	}

	create := func(kind string) domain.WorkItemID {
		t.Helper()
		res, err := w.CreateWorkItem(ctx, kind, "x", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.WorkItem.ID
	}
	if _, err := w.Close(ctx, create("issue")); err != nil {
		t.Errorf("kind without a policy: %v", err)
	}

	id := create("task")
	do := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	finish := func() {
		t.Helper()
		do(w.Lease(ctx, id, false))
		do(w.Start(ctx, id))
		do(w.Complete(ctx, id, "", true))
		do(w.LeaseRelease(ctx, id, ""))
	}
	review := func(actor domain.ActorID, verdict string) {
		t.Helper()
		w.Proj.Config.ActorID = actor
		defer func() { w.Proj.Config.ActorID = worker }()
		do(w.Review(ctx, id, "ok?"))
		do(w.ReviewComplete(ctx, id, "", verdict, ""))
	}
	refused := func(have string) {
		t.Helper()
		_, err := w.Close(ctx, id)
		_, err2 := w.SetStatus(ctx, id, "open", "closed")
		for _, err := range []error{err, err2} {
			if err == nil || !strings.Contains(err.Error(), have+" of 2 required approvals") {
				t.Fatalf("want refusal with %s of 2 approvals, got %v", have, err)
			}
		}
	}

	finish()
	refused("0")
	review(worker, "approve") // own work
	refused("0")
	review("actor_bob", "approve")
	review("actor_bob", "approve") // counts once
	refused("1")
	review("actor_carol", "approve")
	review("actor_carol", "request_changes") // changed their mind
	refused("1")
	finish() // both of Bob's approvals are now stale
	refused("0")
	review("actor_bob", "approve")
	review("actor_carol", "approve")
	do(w.Close(ctx, id))
	do(w.Reopen(ctx, id))
	refused("0")

	// Removing the policy removes the requirement.
	if err := meta.SetRequiredReviews("task", 0); err != nil {
		t.Fatal(err)
	}
	do(nil, w.Proj.DB.SaveMeta(ctx, meta))
	do(w.Close(ctx, id))
}

func TestCreateWithRelationsAndPriority(t *testing.T) {
	w := newTestOps(t)
	ctx := context.Background()
	parent, err := w.Create(ctx, workops.CreateInput{Title: "Parent"})
	if err != nil {
		t.Fatal(err)
	}
	ref := string(parent.SharedID)
	for _, in := range []workops.CreateInput{
		{Title: "T", Priority: "nonsense"},
		{Title: "T", Parent: "nonsense"},
		{Title: "T", DependsOn: []string{ref, "nonsense"}},
		{Title: "T", Labels: []string{"nonsense"}},
	} {
		if _, err := w.Create(ctx, in); err == nil {
			t.Errorf("%+v was accepted", in)
		}
	}
	if items, _ := w.ListWorkItems(ctx, store.WorkItemFilter{}, true); len(items) != 1 {
		t.Errorf("a refused create left items behind: %d", len(items))
	}
	res, err := w.Create(ctx, workops.CreateInput{Title: "Child", Priority: "high", Parent: ref, DependsOn: []string{ref}})
	if err != nil {
		t.Fatal(err)
	}
	if wi := res.WorkItem; wi.Priority != "high" || len(wi.Relations) != 2 {
		t.Errorf("got %+v", wi)
	}
}

func TestTakingOverInterruptedWork(t *testing.T) {
	w := newTestOps(t)
	ctx := context.Background()
	res, err := w.CreateWorkItem(ctx, "task", "T", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	id := res.WorkItem.ID
	start := func() *domain.WorkItem {
		t.Helper()
		if _, err := w.Lease(ctx, id, false); err != nil {
			t.Fatal(err)
		}
		s, err := w.Start(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return s.WorkItem
	}
	start()
	if _, err := w.LeaseRelease(ctx, id, ""); err != nil {
		t.Fatal(err)
	}
	w.Proj.Config.ActorID = "actor_other"
	wi := start()
	if len(wi.Attempts) != 2 || wi.Attempts[0].Status != "abandoned" || wi.Attempts[1].Status != "running" {
		t.Errorf("attempts: %+v", wi.Attempts)
	}
	done, err := w.Complete(ctx, id, "done", true)
	if err != nil {
		t.Fatal(err)
	}
	wi = done.WorkItem
	if wi.Interrupted() != nil || wi.CompletedAttempt == nil {
		t.Errorf("the first attempt still counts as interrupted: %+v", wi)
	}
}

// The file name comes from whoever attached the file.
func TestDownloadStaysInTheDirectory(t *testing.T) {
	w := newTestOps(t)
	ctx := context.Background()
	for i, name := range []string{"../../evil.txt", "/etc/evil.txt", `..\evil.txt`, "..", ""} {
		res, err := w.CreateWorkItem(ctx, "task", "T", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(t.TempDir(), "f")
		if err := os.WriteFile(src, []byte{byte(i)}, 0o644); err != nil {
			t.Fatal(err)
		}
		att, err := w.Attach(ctx, res.WorkItem.ID, src, workops.AttachOptions{})
		if err != nil {
			t.Fatal(err)
		}
		// Rename it as a hostile peer could.
		wi := att.WorkItem
		wi.Artifacts[0].Filename = name
		if err := w.Proj.DB.UpsertWorkItem(ctx, wi); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		path, err := w.Download(ctx, wi.ID, "", dir)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Dir(path) != dir {
			t.Errorf("%q was saved as %s", name, path)
		}
	}
}

func TestCompleteCloses(t *testing.T) {
	ctx := context.Background()
	w := newTestOps(t)
	meta, err := w.LoadMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := meta.SetRequiredReviews("issue", 1); err != nil {
		t.Fatal(err)
	}
	if err := w.Proj.DB.SaveMeta(ctx, meta); err != nil {
		t.Fatal(err)
	}
	var id domain.WorkItemID
	begin := func(kind string) {
		t.Helper()
		res, err := w.CreateWorkItem(ctx, kind, "T", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		id = res.WorkItem.ID
	}
	work := func() {
		t.Helper()
		if _, err := w.Lease(ctx, id, false); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Start(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	complete := func(keepOpen bool, status, because string) {
		t.Helper()
		res, err := w.Complete(ctx, id, "done", keepOpen)
		if err != nil {
			t.Fatal(err)
		}
		if res.WorkItem.Status != status || (because == "") != (res.OpenBecause == "") || !strings.Contains(res.OpenBecause, because) {
			t.Errorf("want %s because %q, got %s because %q", status, because, res.WorkItem.Status, res.OpenBecause)
		}
		if res.WorkItem.LeaseHolder != nil || res.WorkItem.CompletedAttempt == nil {
			t.Errorf("lease or attempt: %+v", res.WorkItem)
		}
	}

	begin("issue")
	work()
	complete(false, "open", "needs approval")
	begin("task")
	work()
	complete(true, "open", "keep it open")
	begin("task")
	work()
	if _, err := w.Review(ctx, id, "ok?"); err != nil {
		t.Fatal(err)
	}
	complete(false, "open", "no verdict yet")

	begin("task")
	work()
	if _, err := w.EvalRequest(ctx, id, "speed", "", "", ""); err != nil {
		t.Fatal(err)
	}
	complete(false, "open", "no verdict yet")

	eval := func(verdict string) (*domain.WorkItem, error) {
		if _, err := w.EvalRequest(ctx, id, "speed", "work_item", "", ""); err != nil {
			return nil, err
		}
		res, err := w.EvalComplete(ctx, id, "", "", "", "", verdict, "", nil)
		if err != nil {
			return nil, err
		}
		return res.WorkItem, nil
	}

	// Rejected work is to be done again, although the item was closed.
	reject := map[string]func() (*domain.WorkItem, error){
		"eval":    func() (*domain.WorkItem, error) { return eval("fail") },
		"discard": func() (*domain.WorkItem, error) { return w.Discard(ctx, id, "attempt", "", "") },
		"review": func() (*domain.WorkItem, error) {
			if _, err := w.Review(ctx, id, "ok?"); err != nil {
				return nil, err
			}
			return w.ReviewComplete(ctx, id, "", "request_changes", "no")
		},
	}
	for name, f := range reject {
		begin("task")
		work()
		complete(false, "closed", "")
		if wi, err := eval("pass"); err != nil || wi.Status != "closed" {
			t.Errorf("a good verdict: %v %+v", err, wi)
		}
		if wi, err := f(); err != nil || wi.Status != "open" {
			t.Errorf("%s: %v %+v", name, err, wi)
		}
		work()
		complete(false, "closed", "")
	}
}
