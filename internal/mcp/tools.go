package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/lenulus/pf/internal/domain"
	"github.com/lenulus/pf/internal/logging"
	"github.com/lenulus/pf/internal/store"
	"github.com/lenulus/pf/internal/workops"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// argKeys returns a sorted slice of argument keys, used at INFO so we can
// see "what fields were passed" without logging the values themselves.
func argKeys(args map[string]any) []string {
	if len(args) == 0 {
		return nil
	}
	out := make([]string, 0, len(args))
	for k := range args {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// redactedArgs returns the safe-to-log subset of args used at DEBUG.
// Values for high-sensitivity fields (body, payload, plan, summary,
// statement, context, error, metrics_json) are intentionally excluded;
// only id-shaped fields and titles round-trip.
func redactedArgs(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	allow := map[string]bool{
		"id": true, "target": true, "actor": true, "to": true,
		"status": true, "kind": true, "scope": true, "verdict": true,
		"subject": true, "subject_kind": true, "rubric_ref": true,
		"eval_id": true, "eval_ref": true, "type": true, "title": true,
		"server": true, "claimed_by": true, "blocked": true,
		"include_closed": true, "ready": true, "next": true, "retryable": true,
		"progress": true, "confidence": true, "duration_secs": true,
		"plan_id": true, "handoff_id": true, "review_id": true,
	}
	out := make(map[string]any, len(allow))
	for k, v := range args {
		if allow[k] {
			out[k] = v
		}
	}
	return out
}

// openOps opens a workops handle, preferring the configured project root.
// The configured logger is attached so workops emits its own structured
// lines (event-appended, sync warnings, etc.) under the same sink.
func openOps(cfg Config) (*workops.WorkOps, error) {
	w, err := workops.Open(workops.Options{Dir: cfg.ProjectRoot, Agent: cfg.Agent, Model: cfg.Model})
	if err != nil {
		return nil, err
	}
	w.SetLogger(cfg.logger())
	return w, nil
}

// jsonResult marshals v as an indented JSON string and wraps it as a tool result.
// jsonResult encodes a result without whitespace and empty fields: agents pay
// for every character. Direct entries of a map, such as an empty list, stay.
func jsonResult(v any) (*mcp.CallToolResult, error) {
	data, err := workops.EncodeJSON(v)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("marshal: %v", err)), nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("marshal: %v", err)), nil
	}
	if _, isMap := v.(map[string]any); isMap {
		for k, sub := range tree.(map[string]any) {
			tree.(map[string]any)[k] = withoutEmpty(sub)
		}
	} else {
		tree = withoutEmpty(tree)
	}
	if data, err = workops.EncodeJSON(tree); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("marshal: %v", err)), nil
	}
	return mcp.NewToolResultText(string(data)), nil
}

func withoutEmpty(v any) any {
	switch v := v.(type) {
	case []any:
		for i := range v {
			v[i] = withoutEmpty(v[i])
		}
	case map[string]any:
		for k, sub := range v {
			switch sub := withoutEmpty(sub).(type) {
			case nil:
				delete(v, k)
			case string:
				if sub == "" {
					delete(v, k)
				}
			case []any:
				if len(sub) == 0 {
					delete(v, k)
				}
			case map[string]any:
				if len(sub) == 0 {
					delete(v, k)
				}
			}
		}
	}
	return v
}

// rawResult encodes a result exactly, for data that is signed.
func rawResult(v any) (*mcp.CallToolResult, error) {
	data, err := workops.EncodeJSON(v)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("marshal: %v", err)), nil
	}
	return mcp.NewToolResultText(string(data)), nil
}

func errResult(err error) (*mcp.CallToolResult, error) {
	return mcp.NewToolResultError(err.Error()), nil
}

type handler func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error)

// withOps is the middleware for every dits_* tool call. It:
//   - mints a request_id (ULID) and threads it through context.Context so
//     downstream workops/store log lines carry the same id;
//   - opens a fresh WorkOps tied to the configured project root;
//   - logs an INFO "tool start" before dispatch and INFO "tool ok" or
//     ERROR "tool failed" after, with tool, dur_ms, request_id, err;
//   - at INFO logs only the *keys* of the tool arguments — values can
//     contain user prompts and bodies, so we redact by default. At DEBUG
//     a safelisted subset is logged; at TRACE the full request payload.
func withOps(cfg Config, h handler) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		logger := cfg.logger()
		reqID := logging.NewRequestID()
		ctx = logging.WithRequestID(ctx, reqID)

		toolName := req.Params.Name
		args := req.GetArguments()

		actorID := ""
		w, err := openOps(cfg)
		if err != nil {
			logger.ErrorContext(ctx, "tool failed",
				slog.String("tool", toolName),
				slog.Any("arg_keys", argKeys(args)),
				slog.Any("err", err),
			)
			return errResult(err)
		}
		defer w.Shutdown()
		actorID = string(w.Proj.Config.ActorID)

		logger.InfoContext(ctx, "tool start",
			slog.String("tool", toolName),
			slog.String("actor_id", actorID),
			slog.Any("arg_keys", argKeys(args)),
		)
		if logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, "tool args (redacted)",
				slog.String("tool", toolName),
				slog.Any("args", redactedArgs(args)),
			)
		}
		if logger.Enabled(ctx, logging.LevelTrace) {
			logger.Log(ctx, logging.LevelTrace, "tool args (full)",
				slog.String("tool", toolName),
				slog.Any("args", args),
			)
		}

		var notices []string
		w.OnNotice = func(msg string) { notices = append(notices, "Note: "+msg) }

		start := time.Now()
		res, hErr := h(ctx, w, req)
		if res != nil && len(notices) > 0 {
			res.Content = append(res.Content, mcp.NewTextContent(strings.Join(notices, "\n")))
		}
		dur := time.Since(start)

		switch {
		case hErr != nil:
			logger.ErrorContext(ctx, "tool failed",
				slog.String("tool", toolName),
				slog.String("actor_id", actorID),
				slog.Int64("dur_ms", dur.Milliseconds()),
				slog.Any("err", hErr),
			)
		case res != nil && res.IsError:
			logger.ErrorContext(ctx, "tool failed",
				slog.String("tool", toolName),
				slog.String("actor_id", actorID),
				slog.Int64("dur_ms", dur.Milliseconds()),
				slog.String("err", "tool returned error result"),
			)
		default:
			logger.InfoContext(ctx, "tool ok",
				slog.String("tool", toolName),
				slog.String("actor_id", actorID),
				slog.Int64("dur_ms", dur.Milliseconds()),
			)
		}
		return res, hErr
	}
}

// resolveID looks up a work item by shared or work item ID and returns its
// canonical WorkItemID, or an error result ready to return.
func resolveID(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (domain.WorkItemID, *mcp.CallToolResult, error) {
	ref := req.GetString("id", "")
	if ref == "" {
		return "", mcp.NewToolResultError("id is required"), nil
	}
	wi, err := w.ResolveWorkItem(ctx, ref)
	if err != nil {
		r, _ := errResult(err)
		return "", r, nil
	}
	return wi.ID, nil, nil
}

func registerTools(s *server.MCPServer, cfg Config) {
	// ---------- Read-only tools ----------

	s.AddTool(newTool("dits_work_list",
		mcp.WithDescription("List work items with optional filters (status, kind, ready, include_closed)."),
		mcp.WithString("status", mcp.Description("Filter by status")),
		mcp.WithString("kind", mcp.Description("Filter by kind")),
		mcp.WithBoolean("ready", mcp.Description("Only items that can be picked up now, most important first: open, not leased, blocked or already completed, and with every dependency (and, for a parent, every child) done")),
		mcp.WithString("claimed_by", mcp.Description("Only items leased by this actor: a name or actor ID, or me")),
		mcp.WithBoolean("blocked", mcp.Description("Filter by blocked state")),
		mcp.WithBoolean("include_closed", mcp.Description("Include closed items")),
		readOnly(),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		w.Refresh(ctx)
		filter := store.WorkItemFilter{
			Status: req.GetString("status", ""),
			Kind:   req.GetString("kind", ""),
		}
		items, err := w.ListWorkItems(ctx, filter, req.GetBool("include_closed", false))
		if err != nil {
			return errResult(err)
		}
		ready := req.GetBool("ready", false)
		claimedBy := req.GetString("claimed_by", "")
		if claimedBy != "" {
			actor, err := w.FindActor(ctx, claimedBy)
			if err != nil {
				return errResult(err)
			}
			claimedBy = string(actor)
		}
		wantBlocked := req.GetBool("blocked", false)
		gotBlockedFlag := false
		if _, ok := req.GetArguments()["blocked"]; ok {
			gotBlockedFlag = true
		}

		q, err := w.Queue(ctx)
		if err != nil {
			return errResult(err)
		}
		if ready {
			items = q.Ready(items)
		}

		var out []domain.WorkItem
		for i := range items {
			wi := items[i]
			if claimedBy != "" {
				if wi.LeaseHolder == nil || string(*wi.LeaseHolder) != claimedBy {
					continue
				}
			}
			if gotBlockedFlag && wi.Blocked != wantBlocked {
				continue
			}
			out = append(out, wi)
		}
		return jsonResult(workops.ItemViews(q, out))
	}))

	s.AddTool(newTool("dits_work_show",
		mcp.WithDescription("Show everything about a work item: what it is, its history of attempts, findings, comments and files, and whether it is ready."),
		mcp.WithString("id", mcp.Description("Work item ID or shared ID"), mcp.Required()),
		readOnly(),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		wi, err := w.RefreshItem(ctx, req.GetString("id", ""))
		if err != nil {
			return errResult(err)
		}
		q, err := w.Queue(ctx)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(workops.ItemView{Item: *wi, Queue: q})
	}))

	s.AddTool(newTool("dits_work_events",
		mcp.WithDescription("Return the full event log for a work item."),
		mcp.WithString("id", mcp.Description("Work item ID or shared ID"), mcp.Required()),
		mcp.WithString("type", mcp.Description("Filter by event type")),
		readOnly(),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		events, err := w.GetEvents(ctx, id)
		if err != nil {
			return errResult(err)
		}
		filter := req.GetString("type", "")
		if filter != "" {
			var filtered []domain.Event
			for _, e := range events {
				if string(e.Type) == filter {
					filtered = append(filtered, e)
				}
			}
			events = filtered
		}
		return rawResult(events)
	}))

	s.AddTool(newTool("dits_meta_show",
		mcp.WithDescription("Show the current meta configuration (allowed kinds, labels, statuses)."),
		readOnly(),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		meta, err := w.LoadMeta(ctx)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(meta)
	}))

	s.AddTool(newTool("dits_identity_show",
		mcp.WithDescription("Show who you are in this project, and the names of others, which work wherever a tool takes an actor."),
		readOnly(),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		who, err := w.People(ctx)
		if err != nil {
			return errResult(err)
		}
		others := map[string]domain.ActorID{}
		for _, n := range who.Names {
			if n.ActorID != who.Me {
				others[who.Show(n.ActorID)] = n.ActorID
			}
		}
		return jsonResult(map[string]any{
			"name":        who.NameOf(who.Me),
			"others":      others,
			"actor_id":    w.Proj.Config.ActorID,
			"project_key": w.Proj.Config.ProjectKey,
		})
	}))

	// ---------- Mutating tools ----------

	s.AddTool(newTool("dits_work_inbox",
		mcp.WithDescription("List what is waiting on you: handoffs to you, plans, reviews and evals to answer, results of items you created or completed that are not closed yet, your interrupted attempts, and unfinished items you have leased or are assigned."),
		readOnly(),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		w.Refresh(ctx)
		q, err := w.Queue(ctx)
		if err != nil {
			return errResult(err)
		}
		who, err := w.People(ctx)
		if err != nil {
			return errResult(err)
		}
		out := []map[string]any{}
		for _, a := range q.Asks(w.ActorID()) {
			out = append(out, map[string]any{
				"id": a.Item.SharedID, "title": a.Item.Title, "kind": a.Kind, "ref": a.ID, "from": a.From, "from_name": who.NameOf(a.From), "text": a.Text, "body": a.Body,
			})
		}
		return jsonResult(map[string]any{"inbox": out, "count": len(out)})
	}))

	s.AddTool(newTool("dits_work_create",
		mcp.WithDescription("Create a new work item."),
		mcp.WithString("title", mcp.Description("Short name of the item"), mcp.Required()),
		mcp.WithString("body", mcp.Description("Details, such as what counts as done")),
		mcp.WithString("kind", mcp.Description("Kind of work, from the kinds in dits_meta_show"), mcp.DefaultString("task")),
		mcp.WithArray("labels", mcp.Description("Labels, from those in dits_meta_show"), mcp.WithStringItems()),
		mcp.WithString("priority", mcp.Description("e.g. low, medium, high, critical")),
		mcp.WithString("parent", mcp.Description("ID of the item this is part of")),
		mcp.WithArray("depends_on", mcp.WithStringItems(), mcp.Description("IDs of items that must be done first")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		res, err := w.Create(ctx, workops.CreateInput{
			Kind:      req.GetString("kind", "task"),
			Title:     req.GetString("title", ""),
			Body:      req.GetString("body", ""),
			Labels:    req.GetStringSlice("labels", nil),
			Priority:  req.GetString("priority", ""),
			Parent:    req.GetString("parent", ""),
			DependsOn: req.GetStringSlice("depends_on", nil),
		})
		if err != nil {
			return errResult(err)
		}
		return jsonResult(map[string]any{
			"work_item": res.WorkItem, "shared_id": res.SharedID,
		})
	}))

	s.AddTool(newTool("dits_work_priority",
		mcp.WithDescription("Change a work item's priority."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("priority", mcp.Required(), mcp.Description("e.g. low, medium, high, critical")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		wi, err := w.SetPriority(ctx, id, req.GetString("priority", ""))
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_lease",
		mcp.WithDescription("Claim a work item of any kind, so nobody else works on it, until LeaseExpiresAt. Do this before working on it. If an attempt of yours was interrupted, it goes on: do not start again. Give id or next."),
		mcp.WithString("id", mcp.Description("Work item ID or shared ID")),
		mcp.WithBoolean("next", mcp.Description("Lease the item you should do next: your own interrupted or assigned work, else the most important one that is free. Agents that ask at once get different items")),
		mcp.WithString("kind", mcp.Description("With next: only items of this kind")),
		mcp.WithBoolean("offline", mcp.Description("Lease without asking the server, if it cannot be reached; someone else may then do the same work")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		kind, offline := req.GetString("kind", ""), req.GetBool("offline", false)
		if req.GetBool("next", false) {
			if req.GetString("id", "") != "" {
				return mcp.NewToolResultError("give either id or next, not both"), nil
			}
			res, err := w.LeaseNext(ctx, kind, offline, 0)
			if err != nil {
				return errResult(err)
			}
			return jsonResult(res)
		}
		if kind != "" {
			return mcp.NewToolResultError("kind goes with next only"), nil
		}
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		res, err := w.Lease(ctx, id, offline)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(res)
	}))

	s.AddTool(newTool("dits_work_lease_renew",
		mcp.WithDescription("Extend your active lease. Call before it expires, and before any step that may outlast it. Never shortens a lease."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithNumber("duration_secs", mcp.Description("Seconds from now until expiry. Defaults to the kind's lease policy; capped by its maximum.")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		res, err := w.LeaseRenew(ctx, id, req.GetInt("duration_secs", 0))
		if err != nil {
			return errResult(err)
		}
		return jsonResult(res)
	}))

	s.AddTool(newTool("dits_work_lease_release",
		mcp.WithDescription("Give up your lease before it expires. Completing or closing an item does this by itself."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("reason", mcp.Description("Why, for others to read")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		wi, err := w.LeaseRelease(ctx, id, req.GetString("reason", ""))
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_start",
		mcp.WithDescription("Begin an attempt at an item you have leased."),
		mcp.WithString("id", mcp.Required()),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		res, err := w.Start(ctx, id)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(res)
	}))

	s.AddTool(newTool("dits_work_checkpoint",
		mcp.WithDescription("Record progress on the current attempt and renew your lease. Check LeaseExpiresAt in the result: the kind's policy may limit renewals."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("summary", mcp.Description("What is done and what comes next, enough for someone else to carry on"), mcp.Required()),
		mcp.WithNumber("progress", mcp.Description("How much is done, from 0 to 1"), mcp.DefaultNumber(0)),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		wi, err := w.Checkpoint(ctx, id, req.GetString("summary", ""), req.GetFloat("progress", 0))
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_complete",
		mcp.WithDescription("Finish an item once the result is checked and in place: complete the current attempt with a summary of what you did, close the item and release the lease. The item stays open if its kind needs approval, a review is pending, or with keep_open; the result says so. A fail/partial eval, discard or reopen returns it to the ready queue."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("summary", mcp.Description("What you did or found, for others to read")),
		mcp.WithBoolean("keep_open", mcp.Description("Do not close the item, because someone has to judge the result first, as with dits_work_eval_request")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		done, err := w.Complete(ctx, id, req.GetString("summary", ""), req.GetBool("keep_open", false))
		if err != nil {
			return errResult(err)
		}
		res, err := jsonResult(done.WorkItem)
		if err == nil && done.OpenBecause != "" {
			res.Content = append(res.Content, mcp.NewTextContent("The item stays open: "+done.OpenBecause))
		}
		return res, err
	}))

	s.AddTool(newTool("dits_work_fail",
		mcp.WithDescription("Fail the current attempt, saying why, for whoever tries next. Without retryable, the item leaves the ready queue until it is reopened."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("error", mcp.Description("What went wrong"), mcp.Required()),
		mcp.WithBoolean("retryable", mcp.Description("True if another attempt could succeed. If false (the default), the item leaves the ready queue until it is reopened.")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		wi, err := w.Fail(ctx, id, req.GetString("error", ""), req.GetBool("retryable", false))
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_observe",
		mcp.WithDescription("Record an investigation observation."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("summary", mcp.Description("What you did or found, for others to read"), mcp.Required()),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		wi, err := w.Observe(ctx, id, req.GetString("summary", ""))
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_finding",
		mcp.WithDescription("Record an investigation finding with a confidence score, or take one back."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("statement", mcp.Description("What you conclude; or, with retract, why the finding is wrong"), mcp.Required()),
		mcp.WithArray("evidence", mcp.WithStringItems(), mcp.Description("Attached files that show it, by name or artifact ID")),
		mcp.WithString("retract", mcp.Description("EventID of a finding to take back")),
		mcp.WithNumber("confidence", mcp.Description("How sure you are, from 0 to 1"), mcp.DefaultNumber(0.5)),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		statement := req.GetString("statement", "")
		if finding := req.GetString("retract", ""); finding != "" {
			wi, err := w.RetractFinding(ctx, id, finding, statement)
			if err != nil {
				return errResult(err)
			}
			return jsonResult(wi)
		}
		wi, err := w.Finding(ctx, id, statement, req.GetFloat("confidence", 0.5), req.GetStringSlice("evidence", nil)...)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_attach",
		mcp.WithDescription("Attach a local file as an artifact to a work item."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("path", mcp.Description("Absolute or relative path to the file"), mcp.Required()),
		mcp.WithString("type", mcp.Description("What it is, from the artifact types in dits_meta_show, e.g. log, patch, report")),
		mcp.WithString("role", mcp.Description("What it is for"), mcp.Enum(domain.SemanticRoles...)),
		mcp.WithString("tool", mcp.Description("Tool that made it")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		res, err := w.Attach(ctx, id, req.GetString("path", ""), workops.AttachOptions{
			Type: req.GetString("type", ""), Role: req.GetString("role", ""), Tool: req.GetString("tool", ""),
		})
		if err != nil {
			return errResult(err)
		}
		return jsonResult(res)
	}))

	s.AddTool(newTool("dits_work_download",
		mcp.WithDescription("Save a file attached to a work item. Existing files are not overwritten."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("artifact", mcp.Description("File name or artifact ID; can be left out if there is only one")),
		mcp.WithString("path", mcp.Description("File or directory to save to"), mcp.Required()),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		path, err := w.Download(ctx, id, req.GetString("artifact", ""), req.GetString("path", ""))
		if err != nil {
			return errResult(err)
		}
		return jsonResult(map[string]any{"path": path})
	}))

	s.AddTool(newTool("dits_work_eval_request",
		mcp.WithDescription("Request a machine evaluation on an attempt/artifact/work item."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("scope", mcp.Description("What to look at or judge"), mcp.Required()),
		mcp.WithString("subject_kind", mcp.Description("attempt | artifact | work_item | finding | plan")),
		mcp.WithString("subject", mcp.Description("Subject reference")),
		mcp.WithString("rubric_ref", mcp.Description("Where the criteria are, if written down")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		res, err := w.EvalRequest(ctx, id,
			req.GetString("scope", ""),
			req.GetString("subject_kind", ""),
			req.GetString("subject", ""),
			req.GetString("rubric_ref", ""),
		)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(res)
	}))

	s.AddTool(newTool("dits_work_eval_complete",
		mcp.WithDescription("Complete an eval with a verdict and optional metrics."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("eval_id", mcp.Description("Defaults to the only pending eval.")),
		mcp.WithString("verdict", mcp.Required(), mcp.Description("pass | fail | partial")),
		mcp.WithString("subject_kind", mcp.Description("attempt, artifact or work_item; defaults to that of the request")),
		mcp.WithString("subject", mcp.Description("ID of the attempt, artifact or work item; defaults to that of the request")),
		mcp.WithString("rubric_ref", mcp.Description("Where the criteria are, if written down")),
		mcp.WithString("summary", mcp.Description("What you did or found, for others to read")),
		mcp.WithString("metrics_json", mcp.Description("Metrics as inline JSON string")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		var metrics json.RawMessage
		if m := req.GetString("metrics_json", ""); m != "" {
			if !json.Valid([]byte(m)) {
				return mcp.NewToolResultError("metrics_json is not valid JSON"), nil
			}
			metrics = json.RawMessage(m)
		}
		res, err := w.EvalComplete(ctx, id,
			req.GetString("eval_id", ""),
			req.GetString("subject_kind", ""),
			req.GetString("subject", ""),
			req.GetString("rubric_ref", ""),
			req.GetString("verdict", ""),
			req.GetString("summary", ""),
			metrics,
		)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(res.WorkItem)
	}))

	s.AddTool(newTool("dits_work_retain",
		mcp.WithDescription("Mark an output (attempt/artifact) as the retained result."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("subject", mcp.Description("ID of the attempt, artifact or work item"), mcp.Required()),
		mcp.WithString("subject_kind", mcp.Description("attempt, artifact or work_item"), mcp.Required()),
		mcp.WithString("reason", mcp.Description("Why, for others to read")),
		mcp.WithString("eval_ref", mcp.Description("Eval this decision rests on")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		wi, err := w.Retain(ctx, id,
			req.GetString("subject_kind", ""),
			req.GetString("subject", ""),
			req.GetString("reason", ""),
			req.GetString("eval_ref", ""),
		)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_discard",
		mcp.WithDescription("Mark an output as discarded/superseded."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("subject", mcp.Description("ID of the attempt, artifact or work item"), mcp.Required()),
		mcp.WithString("subject_kind", mcp.Description("attempt, artifact or work_item"), mcp.Required()),
		mcp.WithString("reason", mcp.Description("Why, for others to read")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		wi, err := w.Discard(ctx, id,
			req.GetString("subject_kind", ""),
			req.GetString("subject", ""),
			req.GetString("reason", ""),
		)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_handoff",
		mcp.WithDescription("Offer a work item to another actor, who accepts or rejects it."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("to", mcp.Description("Name or actor ID; see dits_identity_show"), mcp.Required()),
		mcp.WithString("context", mcp.Description("What the other actor needs to know"), mcp.Required()),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		to, err := w.FindActor(ctx, req.GetString("to", ""))
		if err != nil {
			return errResult(err)
		}
		res, err := w.Handoff(ctx, id, to, req.GetString("context", ""))
		if err != nil {
			return errResult(err)
		}
		return jsonResult(res)
	}))

	registerDecisionTools(s, cfg)

	s.AddTool(newTool("dits_work_link",
		mcp.WithDescription("Add a relation (depends_on, relates_to, etc.) between work items."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("type", mcp.Description("depends_on, blocks, child_of, relates_to or another relation type"), mcp.Required()),
		mcp.WithString("target", mcp.Required(), mcp.Description("Target work item ID or shared ID")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		target, err := w.ResolveWorkItem(ctx, req.GetString("target", ""))
		if err != nil {
			return errResult(fmt.Errorf("target: %w", err))
		}
		wi, err := w.Link(ctx, id, req.GetString("type", ""), target.ID)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_status",
		mcp.WithDescription("Move a work item to another status of its workflow. To claim an item use dits_work_lease, and to finish it dits_work_complete."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("status", mcp.Description("New status, from the workflow in dits_meta_show"), mcp.Required()),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		wi, err := w.ResolveWorkItem(ctx, req.GetString("id", ""))
		if err != nil {
			return errResult(err)
		}
		newWI, err := w.SetStatus(ctx, wi.ID, wi.Status, req.GetString("status", ""))
		if err != nil {
			return errResult(err)
		}
		return jsonResult(newWI)
	}))

	s.AddTool(newTool("dits_work_assign",
		mcp.WithDescription("Make an actor responsible for a work item. This does not claim it: use dits_work_lease for that."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("actor", mcp.Description("Name or actor ID, or me; see dits_identity_show"), mcp.Required()),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		actor, err := w.FindActor(ctx, req.GetString("actor", ""))
		if err != nil {
			return errResult(err)
		}
		wi, err := w.Assign(ctx, id, actor)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_comment",
		mcp.WithDescription("Add a comment to a work item."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("body", mcp.Description("Text of the comment"), mcp.Required()),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		wi, err := w.Comment(ctx, id, req.GetString("body", ""))
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_block",
		mcp.WithDescription("Mark a work item as blocked."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("reason", mcp.Description("Why, for others to read"), mcp.Required()),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		wi, err := w.Block(ctx, id, req.GetString("reason", ""))
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_unblock",
		mcp.WithDescription("Unblock a work item."),
		mcp.WithString("id", mcp.Required()),
		mcp.WithString("reason", mcp.Description("Why, for others to read")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		wi, err := w.Unblock(ctx, id, req.GetString("reason", ""))
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_close",
		mcp.WithDescription("Close a work item: one without an attempt, or one that dits_work_complete left open. Fails if its kind requires approvals (see dits_meta_show) and it doesn't have enough: request one with dits_work_review."),
		mcp.WithString("id", mcp.Required()),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		wi, err := w.Close(ctx, id)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	s.AddTool(newTool("dits_work_reopen",
		mcp.WithDescription("Reopen a closed work item, or return completed or permanently failed work to the ready queue."),
		mcp.WithString("id", mcp.Required()),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, errR, _ := resolveID(ctx, w, req)
		if errR != nil {
			return errR, nil
		}
		wi, err := w.Reopen(ctx, id)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(wi)
	}))

	// ---------- Sync tool ----------
	s.AddTool(newTool("dits_sync",
		mcp.WithDescription("Send your changes to the server and get everyone else's. Until then, others do not see what you did. Optionally override the server URL."),
		mcp.WithString("server", mcp.Description("Server URL override; defaults to the project's configured remote.")),
	), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		serverURL := req.GetString("server", "")
		res, err := w.Sync(ctx, serverURL)
		if err != nil {
			return errResult(err)
		}
		return jsonResult(res)
	}))
}
