package workops

import (
	"context"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/lenulus/dits/internal/domain"
)

// ModelEnv names the model that an agent runs on, for the record.
const ModelEnv = "DITS_MODEL"

// emittedBy says through which agent and which version of dits an event was
// made. Every event made here has it.
func (w *WorkOps) emittedBy() *domain.EmittedBy {
	version := "dev"
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		version = info.Main.Version
	}
	return &domain.EmittedBy{ActorID: w.Proj.Config.ActorID, AgentID: w.Proj.Agent, Version: "dits " + version}
}

// producedBy says what wrote some content: an agent, on a model, with a tool. It
// is nil if none of these is known, as when a person acts.
func (w *WorkOps) producedBy(tool string) *domain.ProducedBy {
	if w.Proj.Agent == "" && w.model == "" && tool == "" {
		return nil
	}
	return &domain.ProducedBy{ActorID: w.Proj.Config.ActorID, AgentID: w.Proj.Agent, Model: w.model, Tool: tool}
}

// findArtifact returns one of an item's artifacts by its ID, file name or
// content hash. ref may be empty if there is only one.
func findArtifact(wi *domain.WorkItem, ref string) (*domain.Artifact, error) {
	if len(wi.Artifacts) == 0 {
		return nil, fmt.Errorf("the item has no artifacts")
	}
	var found *domain.Artifact
	names := make([]string, len(wi.Artifacts))
	for i := range wi.Artifacts {
		a := &wi.Artifacts[i]
		names[i] = fmt.Sprintf("%s (%s)", a.Filename, a.ID)
		if ref == string(a.ID) || ref == a.Filename || ref == a.ContentHash || len(wi.Artifacts) == 1 && ref == "" {
			found = a // the latest, if several have the same name
		}
	}
	switch {
	case found != nil:
		return found, nil
	case ref == "":
		return nil, fmt.Errorf("say which artifact: %s", strings.Join(names, ", "))
	}
	return nil, fmt.Errorf("no artifact %q; there are: %s", ref, strings.Join(names, ", "))
}

func checkRole(role string) error {
	if role == "" || slices.Contains(domain.SemanticRoles, role) {
		return nil
	}
	return fmt.Errorf("unknown role %q; there are: %s", role, strings.Join(domain.SemanticRoles, ", "))
}

// Finding records a conclusion. evidence names artifacts of the item that it
// rests on.
func (w *WorkOps) Finding(ctx context.Context, id domain.WorkItemID, statement string, confidence float64, evidence ...string) (*domain.WorkItem, error) {
	if err := checkFraction("confidence", confidence); err != nil {
		return nil, err
	}
	p := domain.FindingRecordedPayload{Statement: statement, Confidence: confidence, ProducedBy: w.producedBy("")}
	if len(evidence) > 0 {
		wi, err := w.getWorkItem(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, ref := range evidence {
			a, err := findArtifact(wi, ref)
			if err != nil {
				return nil, fmt.Errorf("evidence: %w", err)
			}
			p.EvidenceRefs = append(p.EvidenceRefs, a.ContentHash)
		}
	}
	return w.simpleEvent(ctx, id, domain.EventWorkFindingRecorded, p, false)
}

// RetractFinding takes back a finding that turned out to be wrong. It stays in
// the history. finding may be empty if there is only one.
func (w *WorkOps) RetractFinding(ctx context.Context, id domain.WorkItemID, finding, reason string) (*domain.WorkItem, error) {
	wi, err := w.getWorkItem(ctx, id)
	if err != nil {
		return nil, err
	}
	finding, err = pickPending("finding", finding, wi.Findings, func(f domain.Finding) (string, bool) {
		return string(f.EventID), !f.Retracted
	})
	if err != nil {
		return nil, err
	}
	return w.simpleEvent(ctx, id, domain.EventWorkFindingRetracted,
		domain.FindingRetractedPayload{OriginalEventID: domain.EventID(finding), Reason: reason}, false)
}
