package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/logging"
	"github.com/lenulus/dits/internal/store"
	"github.com/lenulus/dits/internal/workops"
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
// Values for high-sensitivity fields (body, text, plan, summary, reason,
// error, metrics_json) are intentionally excluded;
// only id-shaped fields and titles round-trip.
func redactedArgs(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	allow := map[string]bool{
		"id": true, "target": true, "to": true,
		"status": true, "kind": true, "scope": true, "verdict": true,
		"subject": true, "subject_kind": true, "rubric_ref": true,
		"eval_ref": true, "type": true, "title": true,
		"server": true, "claimed_by": true, "blocked": true,
		"include_closed": true, "ready": true, "next": true, "wait": true, "retryable": true,
		"progress": true, "confidence": true, "duration_secs": true,
		"ref": true, "action": true, "assign": true, "decision": true,
		"priority": true, "role": true, "reopen": true, "keep_open": true,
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

// choice is one of the things that a tool can do. It names, separated by
// spaces, the arguments that it needs and those that it can take besides.
type choice struct {
	needs, takes string
	run          func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error)
}

// choose runs what the value of an argument says, after checking that the other
// arguments fit. One that does not is refused, not ignored: the agent would
// think it had been recorded.
func choose(arg, def string, choices map[string]choice) func(context.Context, *workops.WorkOps, domain.WorkItemID, mcp.CallToolRequest) (any, error) {
	return func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
		value := req.GetString(arg, def)
		c, ok := choices[value]
		if !ok {
			return nil, fmt.Errorf("unknown %s %q; there are: %s", arg, value, strings.Join(slices.Sorted(maps.Keys(choices)), ", "))
		}
		needs, takes := strings.Fields(c.needs), strings.Fields(c.takes)
		given := func(name string) bool { // some agents fill in what they leave out with ""
			v := req.GetArguments()[name]
			list, isList := v.([]any)
			return v != nil && v != "" && !(isList && len(list) == 0)
		}
		var wrong []string
		for _, name := range needs {
			if !given(name) {
				wrong = append(wrong, name+" is required")
			}
		}
		for _, name := range slices.Sorted(maps.Keys(req.GetArguments())) {
			if given(name) && name != "id" && name != arg && !slices.Contains(needs, name) && !slices.Contains(takes, name) {
				wrong = append(wrong, name+" does not apply")
			}
		}
		if len(wrong) > 0 {
			return nil, fmt.Errorf("with %s %s, %s; nothing was done", arg, value, strings.Join(wrong, " and "))
		}
		return c.run(ctx, w, id, req)
	}
}

func registerTools(s *server.MCPServer, cfg Config) {
	str := func(name, desc string, more ...mcp.PropertyOption) mcp.ToolOption {
		return mcp.WithString(name, append([]mcp.PropertyOption{mcp.Description(desc)}, more...)...)
	}
	// tool registers one that returns a result as JSON.
	tool := func(name, desc string, run func(context.Context, *workops.WorkOps, mcp.CallToolRequest) (any, error), opts ...mcp.ToolOption) {
		s.AddTool(newTool(name, append([]mcp.ToolOption{mcp.WithDescription(desc)}, opts...)...), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			res, err := run(ctx, w, req)
			if err != nil {
				return errResult(err)
			}
			if done, ok := res.(*mcp.CallToolResult); ok {
				return done, nil
			}
			return jsonResult(res)
		}))
	}
	// onItem registers one that acts on the work item given by "id".
	onItem := func(name, desc string, run func(context.Context, *workops.WorkOps, domain.WorkItemID, mcp.CallToolRequest) (any, error), opts ...mcp.ToolOption) {
		tool(name, desc, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (any, error) {
			wi, err := w.ResolveWorkItem(ctx, req.GetString("id", ""))
			if err != nil {
				return nil, err
			}
			return run(ctx, w, wi.ID, req)
		}, append([]mcp.ToolOption{mcp.WithString("id", mcp.Required())}, opts...)...)
	}

	// ---------- Read-only tools ----------

	tool("dits_work_inbox", "List what is waiting on you: handoffs to you, plans, reviews and evals to answer, results of items you created or completed that are not closed yet, your interrupted attempts, and unfinished items you have leased or are assigned.",
		inbox, readOnly())

	tool("dits_work_list", "List work items, without the closed ones: titles, and who has each or what it waits for. dits_work_show gives the rest about one, as does dits_work_lease.",
		listItems, readOnly(),
		mcp.WithBoolean("ready", mcp.Description("Only items that can be picked up now, most important first: open, not leased, blocked or already completed, and with every dependency (and, for a parent, every child) done")),
		str("status", "Only items with this status"),
		str("kind", "Only items of this kind"),
		str("claimed_by", "Only items leased by this actor: a name or actor ID, or me"),
		mcp.WithBoolean("blocked", mcp.Description("Only items that are blocked, or, if false, that are not")),
		mcp.WithBoolean("include_closed", mcp.Description("Closed items too")))

	tool("dits_work_show", "Show everything about a work item: what it is, its history of attempts, findings, comments and files, and whether it is ready.",
		func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (any, error) {
			wi, err := w.RefreshItem(ctx, req.GetString("id", ""))
			if err != nil {
				return nil, err
			}
			q, err := w.Queue(ctx)
			return workops.ItemView{Item: *wi, Queue: q}, err
		}, readOnly(), mcp.WithString("id", mcp.Required()))

	onItem("dits_work_events", "Return the event log of a work item. dits_work_show is shorter and usually enough.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			events, err := w.GetEvents(ctx, id)
			if err != nil {
				return nil, err
			}
			if only := req.GetString("type", ""); only != "" {
				events = slices.DeleteFunc(events, func(e domain.Event) bool { return string(e.Type) != only })
			}
			return rawResult(events)
		}, readOnly(), str("type", "Only events of this type, e.g. work.commented"))

	tool("dits_project_show", "Show who you are in this project, the names of others, which work wherever a tool takes an actor, and the settings: kinds, statuses, labels, priorities and so on.",
		showProject, readOnly())

	// ---------- Doing work ----------

	tool("dits_work_lease", "Claim a work item of any kind, so nobody else works on it, until LeaseExpiresAt. Do this before working on it. If an attempt of yours was interrupted, it goes on: do not start again. Give id or next. Also renews or releases a lease of yours.",
		func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (any, error) {
			return lease(ctx, w, req, cfg.gone)
		},
		str("id", "Work item to lease"),
		mcp.WithBoolean("next", mcp.Description("Lease the item you should do next: your own interrupted or assigned work, else the most important one that is free. Agents that ask at once get different items")),
		mcp.WithBoolean("wait", mcp.Description("With next: if nothing is free yet, wait up to 45 seconds for an item. If leased is false in the result, call again to go on waiting, without sleeping, unless all_done is true: then stop")),
		str("kind", "With next: only items of this kind"),
		mcp.WithBoolean("offline", mcp.Description("Lease without asking the server, if it cannot be reached; someone else may then do the same work")),
		str("action", "renew: extend your lease, before it expires and before any step that may outlast it; never shortens it. release: give it up early; completing or closing an item does this by itself", mcp.Enum("lease", "renew", "release"), mcp.DefaultString("lease")),
		mcp.WithNumber("duration_secs", mcp.Description("With renew: seconds from now until expiry. Defaults to the kind's lease policy; capped by its maximum")),
		str("reason", "With release: why, for others to read"))

	onItem("dits_work_start", "Begin another attempt at an item you have leased, after one failed. The first attempt begins with the lease.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			return w.Start(ctx, id)
		})

	onItem("dits_work_checkpoint", "Record progress on the current attempt and renew your lease. Renewals are unlimited, unless the kind's lease policy has max_renewals; LeaseExpiresAt in the result says how long you have.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			return w.Checkpoint(ctx, id, req.GetString("summary", ""), req.GetFloat("progress", 0))
		},
		str("summary", "What is done and what comes next, enough for someone else to carry on", mcp.Required()),
		mcp.WithNumber("progress", mcp.Description("How much is done, from 0 to 1")))

	onItem("dits_work_complete", "Finish an item once the result is checked and in place: complete the current attempt with a summary of what you did, close the item and release the lease. The item stays open if its kind needs approval, a review or eval is pending, or with keep_open; the result says so. A fail/partial eval, discard or reopen returns it to the ready queue.",
		complete,
		str("summary", "What you did or found, for others to read"),
		mcp.WithBoolean("keep_open", mcp.Description("Do not close the item, because someone has to judge the result first; then ask with dits_work_ask")))

	onItem("dits_work_fail", "Fail the current attempt, saying why, for whoever tries next.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			return w.Fail(ctx, id, req.GetString("error", ""), req.GetBool("retryable", false))
		},
		str("error", "What went wrong", mcp.Required()),
		mcp.WithBoolean("retryable", mcp.Description("True if another attempt could succeed. If false (the default), the item leaves the ready queue until it is reopened")))

	// ---------- Recording ----------

	onItem("dits_work_note", "Add to a work item something for others to read.",
		choose("kind", "comment", map[string]choice{
			"comment": {"text", "", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
				return w.Comment(ctx, id, req.GetString("text", ""))
			}},
			"observation": {"text", "", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
				return w.Observe(ctx, id, req.GetString("text", ""))
			}},
			"finding": {"text", "confidence evidence", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
				return w.Finding(ctx, id, req.GetString("text", ""), req.GetFloat("confidence", 0.5), req.GetStringSlice("evidence", nil)...)
			}},
			"retraction": {"text", "ref", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
				return w.RetractFinding(ctx, id, req.GetString("ref", ""), req.GetString("text", ""))
			}},
		}),
		str("text", "The note", mcp.Required()),
		str("kind", "observation: a fact you noticed. finding: a conclusion. retraction: why an earlier finding is wrong", mcp.Enum("comment", "observation", "finding", "retraction"), mcp.DefaultString("comment")),
		mcp.WithNumber("confidence", mcp.Description("Of a finding: how sure you are, from 0 to 1 (default 0.5)")),
		mcp.WithArray("evidence", mcp.WithStringItems(), mcp.Description("Of a finding: attached files that show it, by name or artifact ID")),
		str("ref", "Of a retraction: EventID of the finding. Defaults to the only one"))

	onItem("dits_work_attach", "Attach a local file to a work item.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			return w.Attach(ctx, id, req.GetString("path", ""), workops.AttachOptions{
				Type: req.GetString("type", ""), Role: req.GetString("role", ""), Tool: req.GetString("tool", ""),
			})
		},
		str("path", "Absolute or relative path to the file", mcp.Required()),
		str("type", "What it is, from the artifact types in dits_project_show, e.g. log, patch, report"),
		str("role", "What it is for", mcp.Enum(domain.SemanticRoles...)),
		str("tool", "Tool that made it"))

	onItem("dits_work_download", "Save a file attached to a work item. Existing files are not overwritten.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			path, err := w.Download(ctx, id, req.GetString("artifact", ""), req.GetString("path", ""))
			return map[string]any{"path": path}, err
		},
		str("path", "File or directory to save to", mcp.Required()),
		str("artifact", "File name or artifact ID; can be left out if there is only one"))

	// ---------- Organizing ----------

	tool("dits_work_create", "Create a new work item.",
		func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (any, error) {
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
				return nil, err
			}
			return map[string]any{"work_item": res.WorkItem, "shared_id": res.SharedID}, nil
		},
		str("title", "Short name of the item", mcp.Required()),
		str("body", "Details, such as what counts as done"),
		str("kind", "Kind of work, from the kinds in dits_project_show", mcp.DefaultString("task")),
		mcp.WithArray("labels", mcp.Description("Labels, from those in dits_project_show"), mcp.WithStringItems()),
		str("priority", "e.g. low, medium, high, critical"),
		str("parent", "ID of the item this is part of"),
		mcp.WithArray("depends_on", mcp.WithStringItems(), mcp.Description("IDs of items that must be done first")))

	onItem("dits_work_update", "Change a work item's priority, status or who is responsible. To claim an item use dits_work_lease, and to finish it dits_work_complete.",
		update,
		str("priority", "e.g. low, medium, high, critical"),
		str("status", "New status, from the workflow in dits_project_show"),
		str("assign", "Actor to make responsible: a name or actor ID, or me. This does not claim the item"))

	onItem("dits_work_link", "Relate two work items.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			target, err := w.ResolveWorkItem(ctx, req.GetString("target", ""))
			if err != nil {
				return nil, fmt.Errorf("target: %w", err)
			}
			return w.Link(ctx, id, req.GetString("type", ""), target.ID)
		},
		str("type", "depends_on, blocks, child_of, relates_to or another relation type", mcp.Required()),
		str("target", "ID of the other item", mcp.Required()))

	onItem("dits_work_block", "Mark a work item as blocked, or no longer blocked.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			reason := req.GetString("reason", "")
			switch {
			case !req.GetBool("blocked", true):
				return w.Unblock(ctx, id, reason)
			case reason == "":
				return nil, errors.New("reason is required to block an item; nothing was done")
			}
			return w.Block(ctx, id, reason)
		},
		str("reason", "Why, for others to read"),
		mcp.WithBoolean("blocked", mcp.Description("false: no longer blocked"), mcp.DefaultBool(true)))

	onItem("dits_work_close", "Close a work item: one without an attempt, or one that dits_work_complete left open. Fails if its kind requires approvals (see dits_project_show) and it doesn't have enough: ask for one with dits_work_ask. Or reopen one.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			if req.GetBool("reopen", false) {
				return w.Reopen(ctx, id)
			}
			return w.Close(ctx, id)
		},
		mcp.WithBoolean("reopen", mcp.Description("Instead, reopen a closed item, or return completed or permanently failed work to the ready queue")))

	// ---------- Asking others and answering ----------

	onItem("dits_work_ask", "Ask others something about a work item. It appears in their inbox.",
		choose("kind", "", map[string]choice{
			"handoff": {"text to", "", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
				to, err := w.FindActor(ctx, req.GetString("to", ""))
				if err != nil {
					return nil, err
				}
				return w.Handoff(ctx, id, to, req.GetString("text", ""))
			}},
			"plan": {"text plan", "", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
				return w.Plan(ctx, id, req.GetString("text", ""), req.GetString("plan", ""))
			}},
			"review": {"text", "", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
				return w.Review(ctx, id, req.GetString("text", ""))
			}},
			"eval": {"text", "subject_kind subject rubric_ref", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
				return w.EvalRequest(ctx, id, req.GetString("text", ""), req.GetString("subject_kind", ""), req.GetString("subject", ""), req.GetString("rubric_ref", ""))
			}},
		}),
		str("kind", "handoff: offer the item to another actor. plan: propose how to do it. review: have a person judge it. eval: have another agent judge it", mcp.Required(), mcp.Enum("handoff", "plan", "review", "eval")),
		str("text", "What the other needs to know or judge; for a plan, the plan in one line", mcp.Required()),
		str("to", "Of a handoff: name or actor ID; see dits_project_show"),
		str("plan", "The plan, in as many lines as needed"),
		str("subject_kind", "Of an eval: attempt, artifact, work_item, finding or plan"),
		str("subject", "Of an eval: ID of what to judge"),
		str("rubric_ref", "Of an eval: where the criteria are, if written down"))

	onItem("dits_work_answer", "Answer what others asked, as listed in dits_work_inbox. A review is a person's: answer one only to pass on what a person decided.",
		choose("kind", "", map[string]choice{
			"handoff": {"verdict", "text ref", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
				accept, err := accepts(req)
				if err != nil {
					return nil, err
				}
				return w.DecideHandoff(ctx, id, domain.HandoffID(req.GetString("ref", "")), accept, req.GetString("text", ""))
			}},
			"plan": {"verdict", "text ref", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
				accept, err := accepts(req)
				if err != nil {
					return nil, err
				}
				return w.DecidePlan(ctx, id, domain.EventID(req.GetString("ref", "")), accept, req.GetString("text", ""))
			}},
			"review": {"verdict", "text ref", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
				return w.ReviewComplete(ctx, id, domain.ReviewID(req.GetString("ref", "")), req.GetString("verdict", ""), req.GetString("text", ""))
			}},
			"eval": {"verdict", "text ref metrics_json", completeEval},
		}),
		str("kind", "As in the inbox", mcp.Required(), mcp.Enum("handoff", "plan", "review", "eval")),
		str("verdict", "Of a handoff or plan: accept or reject. Of a review: approve, request_changes or reject. Of an eval: pass, fail or partial. Accepting a handoff does not lease the item", mcp.Required()),
		str("text", "Why, for others to read. Required to reject a handoff or plan"),
		str("ref", "Which one, from the inbox. Defaults to the only one pending"),
		str("metrics_json", "Of an eval: metrics as a JSON string"))

	onItem("dits_work_outcome", "Mark an attempt or artifact as the result to keep, or as discarded.",
		choose("decision", "", map[string]choice{
			"retain": {"subject subject_kind", "reason eval_ref", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
				return w.Retain(ctx, id, req.GetString("subject_kind", ""), req.GetString("subject", ""), req.GetString("reason", ""), req.GetString("eval_ref", ""))
			}},
			"discard": {"subject subject_kind", "reason", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
				return w.Discard(ctx, id, req.GetString("subject_kind", ""), req.GetString("subject", ""), req.GetString("reason", ""))
			}},
		}),
		str("decision", "What becomes of it", mcp.Required(), mcp.Enum("retain", "discard")),
		str("subject_kind", "attempt, artifact or work_item", mcp.Required()),
		str("subject", "ID of the attempt, artifact or work item", mcp.Required()),
		str("reason", "Why, for others to read"),
		str("eval_ref", "With retain: the eval this rests on"))

	// ---------- Sync ----------

	tool("dits_sync", "Send new items, comments, findings and other such changes to the server. Not needed after dits_work_lease, start, checkpoint, complete or fail, which sync by themselves, nor to get the latest: tools that show or lease items do that.",
		func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (any, error) {
			return w.Sync(ctx, req.GetString("server", ""))
		},
		str("server", "Server URL, if not the project's own"))
}

func inbox(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (any, error) {
	w.Refresh(ctx)
	q, err := w.Queue(ctx)
	if err != nil {
		return nil, err
	}
	who, err := w.People(ctx)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, a := range q.Asks(w.ActorID()) {
		out = append(out, map[string]any{
			"id": a.Item.SharedID, "title": a.Item.Title, "kind": a.Kind, "ref": a.ID, "from": a.From, "from_name": who.NameOf(a.From), "text": a.Text, "body": a.Body,
		})
	}
	return map[string]any{"inbox": out, "count": len(out)}, nil
}

// whyNone explains an empty list: agents could not tell whether to wait for
// work or whether all was done. found is what there is before leaving out what
// is not ready. If it is not fresh, others may have added work since.
func whyNone(q *domain.Queue, found []domain.WorkItem, filter store.WorkItemFilter, fresh bool) string {
	all := q.Items()
	if len(all) == 0 && fresh {
		return "There are no items yet. Add one with dits_work_create."
	}
	if filter.Status != "" || filter.ClaimedBy != "" || filter.Blocked != nil {
		return "No item fits all that you asked for."
	}
	why := workops.NothingFree(q, found, filter.Kind)
	if errors.As(why, new(*workops.NothingFreeError)) {
		return fmt.Sprintf("There is unfinished work, but %v. See who and what without ready. To wait for an item, use dits_work_lease with next and wait.", why)
	}
	if !fresh {
		return "No unfinished work is known here, but there may be some: the server could not be reached. Try again later."
	}
	return fmt.Sprintf("All done: %v. include_closed shows what was finished.", why)
}

func listItems(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (any, error) {
	fresh := w.Refresh(ctx)
	filter := store.WorkItemFilter{Status: req.GetString("status", ""), Kind: req.GetString("kind", "")}
	if by := req.GetString("claimed_by", ""); by != "" {
		actor, err := w.FindActor(ctx, by)
		if err != nil {
			return nil, err
		}
		filter.ClaimedBy = actor
	}
	if _, ok := req.GetArguments()["blocked"]; ok {
		blocked := req.GetBool("blocked", false)
		filter.Blocked = &blocked
	}
	items, err := w.ListWorkItems(ctx, filter, req.GetBool("include_closed", false))
	if err != nil {
		return nil, err
	}
	q, err := w.Queue(ctx)
	if err != nil {
		return nil, err
	}
	found := items
	if req.GetBool("ready", false) {
		items = q.Ready(found)
	}
	who, err := w.People(ctx)
	if err != nil {
		return nil, err
	}
	res, err := jsonResult(workops.ItemRows(q, items, who))
	if err == nil && len(items) == 0 {
		res.Content = append(res.Content, mcp.NewTextContent(whyNone(q, found, filter, fresh)))
	}
	return res, err
}

func showProject(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (any, error) {
	who, err := w.People(ctx)
	if err != nil {
		return nil, err
	}
	meta, err := w.LoadMeta(ctx)
	if err != nil {
		return nil, err
	}
	others := map[string]domain.ActorID{}
	for _, n := range who.Names {
		if n.ActorID != who.Me {
			others[who.Show(n.ActorID)] = n.ActorID
		}
	}
	return map[string]any{
		"name":     who.NameOf(who.Me),
		"actor_id": w.Proj.Config.ActorID,
		"others":   others,
		"settings": meta,
	}, nil
}

// nothingLeased says whether to go on waiting. It is no error: agents could not
// tell "nothing yet" from a failure, nor from the end of all work.
func nothingLeased(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest, wait time.Duration, why error) (any, error) {
	res := map[string]any{"leased": false, "all_done": false}
	if errors.As(why, new(*workops.AllDoneError)) {
		if w.Proj.Config.ServerURL != "" && req.GetBool("offline", false) {
			res["message"] = "No unfinished work is known here, but the server was not asked: there may be some."
			return res, nil
		}
		res["all_done"] = true
		res["message"] = fmt.Sprintf("Stop: %v.", why)
		return res, nil
	}
	if wait > 0 {
		res["message"] = fmt.Sprintf("Nothing yet: waited %s, but %v. Call this again to go on waiting.", wait, why)
	} else {
		res["message"] = fmt.Sprintf("Nothing yet: %v. Set wait to wait for an item.", why)
	}
	q, err := w.Queue(ctx)
	if err != nil {
		return nil, err
	}
	who, err := w.People(ctx)
	if err != nil {
		return nil, err
	}
	kind := req.GetString("kind", "")
	held := []string{}
	for _, wi := range q.Items() {
		if wi.LeaseHolder != nil && !q.IsDone(&wi) && (kind == "" || wi.Kind == kind) {
			held = append(held, workops.DisplayID(&wi)+" "+workops.StateNote(q, &wi, who))
		}
	}
	res["in_progress"] = held
	return res, nil
}

// leaseWait is how long a call waits for work. Clients commonly give up on a
// call after 60 seconds.
var leaseWait = 45 * time.Second

func lease(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest, gone <-chan struct{}) (any, error) {
	next := req.GetBool("next", false)
	take := choice{"id", "next offline", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
		return w.Lease(ctx, id, req.GetBool("offline", false))
	}}
	if next {
		if req.GetString("id", "") != "" {
			return nil, errors.New("give either id or next, not both")
		}
		take = choice{"", "next wait kind offline", func(ctx context.Context, w *workops.WorkOps, _ domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			var wait time.Duration
			if req.GetBool("wait", false) {
				wait = leaseWait
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
				go func() {
					select {
					case <-gone:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			res, err := w.LeaseNext(ctx, req.GetString("kind", ""), req.GetBool("offline", false), wait)
			if errors.As(err, new(*workops.NothingFreeError)) || errors.As(err, new(*workops.AllDoneError)) {
				return nothingLeased(ctx, w, req, wait, err)
			}
			return res, err
		}}
	}
	run := choose("action", "lease", map[string]choice{
		"lease": take,
		"renew": {"id", "duration_secs", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			return w.LeaseRenew(ctx, id, req.GetInt("duration_secs", 0))
		}},
		"release": {"id", "reason", func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			return w.LeaseRelease(ctx, id, req.GetString("reason", ""))
		}},
	})
	var id domain.WorkItemID
	if ref := req.GetString("id", ""); ref != "" {
		wi, err := w.ResolveWorkItem(ctx, ref)
		if err != nil {
			return nil, err
		}
		id = wi.ID
	}
	return run(ctx, w, id, req)
}

func complete(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
	done, err := w.Complete(ctx, id, req.GetString("summary", ""), req.GetBool("keep_open", false))
	if err != nil {
		return nil, err
	}
	res, err := jsonResult(done.WorkItem)
	if err != nil {
		return nil, err
	}
	say := "The item is closed."
	if done.OpenBecause != "" {
		say = "The item stays open: " + strings.TrimSuffix(done.OpenBecause, ".") + "."
	}
	if w.Shared {
		say += " Others can see this now; there is no need for dits_sync."
	}
	res.Content = append(res.Content, mcp.NewTextContent(say))
	return res, err
}

func update(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
	var wi *domain.WorkItem
	var done []string
	for _, change := range []struct {
		arg string
		run func(value string) (*domain.WorkItem, error)
	}{
		{"assign", func(v string) (*domain.WorkItem, error) {
			actor, err := w.FindActor(ctx, v)
			if err != nil {
				return nil, err
			}
			return w.Assign(ctx, id, actor)
		}},
		{"priority", func(v string) (*domain.WorkItem, error) { return w.SetPriority(ctx, id, v) }},
		{"status", func(v string) (*domain.WorkItem, error) {
			now, err := w.ResolveWorkItem(ctx, string(id))
			if err != nil {
				return nil, err
			}
			return w.SetStatus(ctx, id, now.Status, v)
		}},
	} {
		value := req.GetString(change.arg, "")
		if value == "" {
			continue
		}
		var err error
		if wi, err = change.run(value); err != nil {
			if len(done) > 0 {
				err = fmt.Errorf("%w (already changed: %s)", err, strings.Join(done, ", "))
			}
			return nil, err
		}
		done = append(done, change.arg)
	}
	if wi == nil {
		return nil, errors.New("give priority, status or assign; nothing was done")
	}
	return wi, nil
}

// accepts reads the verdict on a handoff or a plan.
func accepts(req mcp.CallToolRequest) (bool, error) {
	switch v := req.GetString("verdict", ""); {
	case v == "accept":
		return true, nil
	case v != "reject":
		return false, fmt.Errorf("unknown verdict %q: use accept or reject", v)
	case req.GetString("text", "") == "":
		return false, errors.New("text is required to reject: say why; nothing was done")
	}
	return false, nil
}

func completeEval(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
	verdict := req.GetString("verdict", "")
	if !slices.Contains([]string{"pass", "fail", "partial"}, verdict) {
		return nil, fmt.Errorf("unknown verdict %q: use pass, fail or partial", verdict)
	}
	var metrics json.RawMessage
	if m := req.GetString("metrics_json", ""); m != "" {
		if !json.Valid([]byte(m)) {
			return nil, errors.New("metrics_json is not valid JSON; nothing was done")
		}
		metrics = json.RawMessage(m)
	}
	res, err := w.EvalComplete(ctx, id, req.GetString("ref", ""), "", "", "", verdict, req.GetString("text", ""), metrics)
	if err != nil {
		return nil, err
	}
	return res.WorkItem, nil
}
