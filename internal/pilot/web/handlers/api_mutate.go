// The prototype write API: a single JSON endpoint, POST /api/mutate, that the
// embedded React app (/app) fires after each optimistic local update. Every
// request names one prototype action and carries its args; the handler maps it
// to exactly one mcp.Client mutator (sometimes two, for the few actions that
// are inherently a create-then-link or an accept-both). It returns
// {"ok":true}, with the new item's "id" after a create, or {"ok":false,"error":"…"}.
//
// The prototype speaks in shared ids (PROJ-204, DB-091, OA-031, …). The dits_*
// tools resolve shared ids themselves, so ids pass straight through to the
// client. This file uses only s.Client + stdlib (no DITS-core imports), per the
// pilot import boundary.
package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/lenulus/pf/internal/pilot/mcp"
)

// registerAPIMutate wires the JSON write endpoint. Called from Register().
func (s *Server) registerAPIMutate(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/mutate", s.postAPIMutate)
}

// mutateReq is the wire shape: an action discriminator plus a flat bag of args.
// Each action reads the subset of fields it needs; absent fields decode to "".
type mutateReq struct {
	Action string `json:"action"`
	ID     string `json:"id"`

	// Generic field edits (updateMilestone / updateRfc patches arrive as a
	// {field: value} map so the prototype can send any single-field patch).
	Patch map[string]any `json:"patch"`

	// ACK lifecycle.
	Who    string `json:"who"`    // specifier | builder
	AckAct string `json:"ackAct"` // accepted | rejected | pending
	Note   string `json:"note"`

	// ACK file fields.
	ScopeSummary       string `json:"scopeSummary"`
	DeliveryTiming     string `json:"deliveryTiming"`
	TargetOutcome      string `json:"targetOutcome"`
	AcceptanceCriteria string `json:"acceptanceCriteria"`

	// Journal entries (status / risk / next / generic log).
	Body     string `json:"body"`
	Severity string `json:"severity"`
	Owner    string `json:"owner"`
	By       string `json:"by"`
	Kind     string `json:"kind"` // log-entry kind, or work kind for create

	// Role bindings.
	Role     string `json:"role"`
	Actor    string `json:"actor"`
	FromID   string `json:"fromId"`
	FromRole string `json:"fromRole"`

	// Classification.
	Taxonomy string `json:"taxonomy"`
	Node     string `json:"node"`

	// Dependencies / lineage.
	Dep   string `json:"dep"`
	RfcID string `json:"rfcId"`

	// Schedule.
	Stages []mcp.Stage `json:"stages"`

	// Create.
	Title string `json:"title"`
}

// postAPIMutate decodes one mutation request, dispatches it to the client, and
// writes the JSON envelope. The UI has already updated optimistically; on an
// error it shows the message and reloads /api/data.
func (s *Server) postAPIMutate(w http.ResponseWriter, r *http.Request) {
	var req mutateReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeMutateJSON(w, http.StatusBadRequest, "", "bad request: "+err.Error())
		return
	}
	newID, err := s.dispatchMutate(r.Context(), req)
	s.Indicators.Invalidate() // even on an error: an earlier step may have been saved
	if err != nil {
		writeMutateJSON(w, http.StatusBadGateway, newID, err.Error())
		return
	}
	writeMutateJSON(w, http.StatusOK, newID, "")
}

// dispatchMutate routes one action to its mcp.Client mutator(s). Unknown
// actions and fields are errors: the app must not show a change as saved when
// nothing was. newID is set by actions that create an item.
func (s *Server) dispatchMutate(ctx context.Context, req mutateReq) (newID string, err error) {
	c := s.Client
	switch req.Action {
	case "updateMilestone", "updateRfc":
		return "", s.applyPatch(ctx, req.ID, req.Patch)

	case "setAck":
		return "", ackAction(ctx, c, req.ID, req.Who, req.AckAct, req.Note)
	case "acceptBoth", "commitAck":
		if err := c.AckAccept(ctx, req.ID, "specifier", req.Note); err != nil {
			return "", err
		}
		return "", c.AckAccept(ctx, req.ID, "builder", req.Note)
	case "amendAck":
		// Material amendment that auto-clears both ACKs (scope_change default).
		amendType := req.Kind
		if amendType == "" {
			amendType = "scope_change"
		}
		return "", c.AckAmend(ctx, req.ID, amendType, nil, req.Note)
	case "fileCommitment":
		return "", c.AckFile(ctx, req.ID, req.ScopeSummary, req.DeliveryTiming, req.TargetOutcome, req.AcceptanceCriteria)

	case "addStatusUpdate":
		return "", c.Observe(ctx, req.ID, req.Body, obsData(mcp.ObsData{EntryType: "status"}))
	case "addRisk":
		sev := req.Severity
		if sev == "" {
			sev = "medium"
		}
		return "", c.Observe(ctx, req.ID, req.Body, obsData(mcp.ObsData{EntryType: "risk", Severity: sev, By: req.By}))
	case "addNextStep":
		return "", c.Observe(ctx, req.ID, req.Body, obsData(mcp.ObsData{EntryType: "next", Owner: req.Owner}))
	case "addLogEntry":
		return "", c.Observe(ctx, req.ID, req.Body, obsData(mcp.ObsData{EntryType: req.Kind}))

	case "updateBinding":
		// Sets the actor on a role; clearing it unbinds. FromID and FromRole are
		// where a moved binding was: the new one is made before the old one goes,
		// so a refusal loses nothing.
		if err := s.bindOrUnbind(ctx, req.ID, req.Role, req.Actor); err != nil {
			return "", err
		}
		if req.FromID == "" || (req.FromID == req.ID && req.FromRole == req.Role) {
			return "", nil
		}
		return "", s.bindOrUnbind(ctx, req.FromID, req.FromRole, "")

	case "addDep":
		return "", c.Link(ctx, req.ID, "depends_on", req.Dep)
	case "removeDep":
		return "", c.Unlink(ctx, req.ID, "depends_on", req.Dep)

	case "setStages":
		return "", c.ScheduleSet(ctx, req.ID, req.Stages)

	case "spawnMilestone":
		newID, err = c.WorkCreate(ctx, "milestone", req.Title, req.Body)
		if err == nil && req.RfcID != "" {
			err = c.Link(ctx, newID, "derived_from", req.RfcID)
		}
		return newID, err
	case "newMilestone":
		return c.WorkCreate(ctx, "milestone", req.Title, req.Body)
	case "newRfc":
		return c.WorkCreate(ctx, "rfc", req.Title, req.Body)
	case "newDecision":
		return c.WorkCreate(ctx, "decision_block", req.Title, req.Body)

	case "updateDecision":
		return "", s.applyDecisionPatch(ctx, req.ID, req.Patch)
	case "updateOutcome":
		return "", s.applyOutcomePatch(ctx, req.ID, req.Patch)

	default:
		return "", fmt.Errorf("unknown action %q", req.Action)
	}
}

// applyPatch maps a milestone/rfc field patch ({field: value}) to the client
// mutator that owns that field. The prototype sends one field per call.
func (s *Server) applyPatch(ctx context.Context, id string, patch map[string]any) error {
	c := s.Client
	for k, v := range patch {
		switch k {
		case "title":
			if err := c.SetTitle(ctx, id, str(v)); err != nil {
				return err
			}
		case "status":
			if err := c.SetStatus(ctx, id, str(v)); err != nil {
				return err
			}
		case "ryg":
			if err := c.FieldSet(ctx, id, "ryg", str(v)); err != nil {
				return err
			}
		case "target":
			if err := c.FieldSet(ctx, id, "target", str(v)); err != nil {
				return err
			}
		case "targetPrecision":
			if err := c.FieldSet(ctx, id, "target_precision", str(v)); err != nil {
				return err
			}
		case "customerVisible":
			if err := c.FieldSet(ctx, id, "customer_visible", boolStr(v)); err != nil {
				return err
			}
		case "targetISO":
			if err := c.FieldSet(ctx, id, "target_iso", str(v)); err != nil {
				return err
			}
		case "acceptance":
			if err := c.FieldSet(ctx, id, "acceptance_criteria", str(v)); err != nil {
				return err
			}
		case "statusNarrative":
			if str(v) == "" {
				return errors.New("a status update can't be empty")
			}
			if err := c.Observe(ctx, id, str(v), obsData(mcp.ObsData{EntryType: "status"})); err != nil {
				return err
			}
		case "specifier", "builder", "pilot":
			if err := s.bindOrUnbind(ctx, id, k, str(v)); err != nil {
				return err
			}
		case "orgNode":
			if err := s.reclassify(ctx, id, "org", str(v)); err != nil {
				return err
			}
		case "productNode":
			if err := s.reclassify(ctx, id, "product", str(v)); err != nil {
				return err
			}
		case "summary", "body":
			if err := c.SetBody(ctx, id, str(v)); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s can't be edited here", k)
		}
	}
	return nil
}

// applyDecisionPatch maps a DecisionBlock patch: status → SetStatus (resolved /
// escalated drive the lifecycle), summary → SetTitle, owner → FieldSet.
func (s *Server) applyDecisionPatch(ctx context.Context, id string, patch map[string]any) error {
	c := s.Client
	for k, v := range patch {
		switch k {
		case "status":
			if err := c.SetStatus(ctx, id, str(v)); err != nil {
				return err
			}
		case "summary": // shown from the title
			if err := c.SetTitle(ctx, id, str(v)); err != nil {
				return err
			}
		case "owner":
			if err := c.FieldSet(ctx, id, "owner", str(v)); err != nil {
				return err
			}
		case "idleDays": // computed; the app sends it along with a status
		default:
			return fmt.Errorf("%s can't be edited here", k)
		}
	}
	return nil
}

// applyOutcomePatch maps an OutcomeAssessment patch: result/value/by → FieldSet,
// note → SetBody, status → SetStatus.
func (s *Server) applyOutcomePatch(ctx context.Context, id string, patch map[string]any) error {
	c := s.Client
	for k, v := range patch {
		switch k {
		case "result":
			if err := c.FieldSet(ctx, id, "verdict", str(v)); err != nil {
				return err
			}
		case "value":
			if err := c.FieldSet(ctx, id, "value", str(v)); err != nil {
				return err
			}
		case "note":
			if err := c.SetBody(ctx, id, str(v)); err != nil {
				return err
			}
		case "status":
			if err := c.SetStatus(ctx, id, str(v)); err != nil {
				return err
			}
		case "by":
			if err := c.FieldSet(ctx, id, "evaluator", str(v)); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s can't be edited here", k)
		}
	}
	return nil
}

// ackAction maps an ACK state picked in the app to the client.
func ackAction(ctx context.Context, c mcp.Client, id, who, action, note string) error {
	switch action {
	case "accepted":
		return c.AckAccept(ctx, id, who, note)
	case "rejected":
		return c.AckReject(ctx, id, who, note)
	case "pending":
		return c.AckClear(ctx, id, who)
	}
	return fmt.Errorf("unknown ACK state %q", action)
}

// obsData marshals an ObsData blob for an Observe call (best-effort; an
// un-marshalable struct yields a nil blob, which Observe tolerates).
func obsData(d mcp.ObsData) json.RawMessage {
	raw, err := json.Marshal(d)
	if err != nil {
		return nil
	}
	return raw
}

// str renders a JSON-decoded scalar as a string (numbers/bools included).
func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", t)
	}
}

// boolStr renders a JSON-decoded value as "true"/"false" (customer_visible is
// stored as a string field on the substrate).
func boolStr(v any) string {
	if b, ok := v.(bool); ok && b {
		return "true"
	}
	if s, ok := v.(string); ok && s == "true" {
		return "true"
	}
	return "false"
}

// writeMutateJSON writes the response with the given status. errMsg is empty on
// success. newID can come with an error, if a later step failed after a create.
func writeMutateJSON(w http.ResponseWriter, status int, newID, errMsg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	resp := map[string]any{"ok": errMsg == ""}
	if errMsg != "" {
		resp["error"] = errMsg
	}
	if newID != "" {
		resp["id"] = newID
	}
	_ = json.NewEncoder(w).Encode(resp)
}
