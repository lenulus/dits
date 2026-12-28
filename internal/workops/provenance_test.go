package workops_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/project"
	"github.com/lenulus/dits/internal/workops"
)

func TestProvenance(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	proj, err := project.Init(root, "WTEST")
	if err != nil {
		t.Fatal(err)
	}
	proj.DB.Close()
	file := filepath.Join(root, "trace.json")
	if err := os.WriteFile(file, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A person: nothing to say about what wrote it.
	t.Setenv(project.AgentEnv, "")
	t.Setenv(workops.ModelEnv, "")
	person, err := workops.Open(workops.Options{Dir: root})
	if err != nil {
		t.Fatal(err)
	}
	item, err := person.CreateWorkItem(ctx, "task", "x", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	id := item.WorkItem.ID
	wi, err := person.Comment(ctx, id, "by hand")
	if err != nil || wi.Comments[0].ProducedBy != nil {
		t.Fatalf("%v %+v", err, wi)
	}
	person.Shutdown()

	t.Setenv(workops.ModelEnv, "model-1")
	w, err := workops.Open(workops.Options{Dir: root, Agent: "bot"})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Shutdown()
	if _, err := w.Attach(ctx, id, file, workops.AttachOptions{Role: "nonsense"}); err == nil || !strings.Contains(err.Error(), "evidence, proposal") {
		t.Errorf("role: %v", err)
	}
	if _, err := w.Attach(ctx, id, file, workops.AttachOptions{Type: "nonsense"}); err == nil || !strings.Contains(err.Error(), "trace") {
		t.Errorf("type: %v", err)
	}
	att, err := w.Attach(ctx, id, file, workops.AttachOptions{Type: "trace", Role: "evidence", Tool: "profiler"})
	if err != nil {
		t.Fatal(err)
	}
	if a := att.WorkItem.Artifacts[0]; a.ArtifactType != "trace" || a.SemanticRole != "evidence" || a.ProducedBy == nil || a.ProducedBy.Tool != "profiler" || a.ProducedBy.Model != "model-1" {
		t.Errorf("artifact: %+v %+v", a, a.ProducedBy)
	}
	if _, err := w.Finding(ctx, id, "slow", 0.9, "other.json"); err == nil || !strings.Contains(err.Error(), "trace.json") {
		t.Errorf("unknown evidence: %v", err)
	}
	if wi, err = w.Finding(ctx, id, "slow", 0.9, "trace.json"); err != nil {
		t.Fatal(err)
	}
	f := wi.Findings[0]
	if len(f.EvidenceRefs) != 1 || f.EvidenceRefs[0] != att.Hash || f.ProducedBy.AgentID != "bot" || f.ProducedBy.ActorID != w.ActorID() {
		t.Errorf("finding: %+v %+v", f, f.ProducedBy)
	}
	if wi, err = w.RetractFinding(ctx, id, "", "wrong"); err != nil || !wi.Findings[0].Retracted {
		t.Errorf("retract: %v %+v", err, wi)
	}
	if _, err = w.RetractFinding(ctx, id, "", "again"); err == nil {
		t.Error("nothing is left to retract")
	}

	events, err := w.GetEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.EmittedBy == nil || e.EmittedBy.ActorID != e.ActorID || !strings.HasPrefix(e.EmittedBy.Version, "dits ") || (e.EmittedBy.AgentID == "bot") != (e.ActorID == w.ActorID()) {
			t.Errorf("%s: %+v", e.Type, e.EmittedBy)
		}
	}
	if last := events[len(events)-1]; last.Type != domain.EventWorkFindingRetracted {
		t.Errorf("last event: %s", last.Type)
	}
}
