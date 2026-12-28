package mcp

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lenulus/dits/internal/project"
	mcpgo "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// agentTools returns functions that call tools as an agent. The second one
// expects an error.
func agentTools(t *testing.T, root, agent string) (ok, fails func(tool string, args map[string]any) string) {
	t.Helper()
	cli, err := mcpgo.NewInProcessClient(NewServer(Config{ProjectRoot: root, Agent: agent}))
	require.NoError(t, err)
	t.Cleanup(func() { cli.Close() })
	ctx := context.Background()
	require.NoError(t, cli.Start(ctx))
	init := mcp.InitializeRequest{}
	init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	_, err = cli.Initialize(ctx, init)
	require.NoError(t, err)
	call := func(wantErr bool) func(string, map[string]any) string {
		return func(tool string, args map[string]any) string {
			t.Helper()
			req := mcp.CallToolRequest{}
			req.Params.Name, req.Params.Arguments = tool, args
			res, err := cli.CallTool(ctx, req)
			require.NoError(t, err)
			require.Equal(t, wantErr, res.IsError, "%s %v: %s", tool, args, contentString(res))
			return contentString(res)
		}
	}
	return call(false), call(true)
}

type args = map[string]any

func newProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	proj, err := project.Init(root, "TEST")
	require.NoError(t, err)
	require.NoError(t, proj.DB.Close())
	return root
}

func TestAskAndAnswer(t *testing.T) {
	root := newProject(t)
	ann, annFails := agentTools(t, root, "ann")
	bob, bobFails := agentTools(t, root, "bob")
	bob("dits_work_inbox", nil) // now ann knows bob
	const id = "TEST-1"
	ann("dits_work_create", args{"title": "x"})

	type asked struct {
		Inbox []struct{ Kind, Ref, Text, Body string }
	}
	inbox := func() (a asked) {
		t.Helper()
		require.NoError(t, json.Unmarshal([]byte(bob("dits_work_inbox", nil)), &a))
		return a
	}
	for _, c := range []struct {
		ask, answer args
		result      string
	}{
		{args{"kind": "plan", "text": "short", "plan": "long"}, args{"verdict": "accept"}, `"accepted"`},
		{args{"kind": "plan", "text": "short", "plan": "long"}, args{"verdict": "reject", "text": "no"}, `"rejected"`},
		{args{"kind": "handoff", "text": "yours", "to": "bob"}, args{"verdict": "reject", "text": "busy"}, `"busy"`},
		{args{"kind": "review", "text": "ok?"}, args{"verdict": "approve"}, `"approve"`},
		{args{"kind": "eval", "text": "fast?", "subject_kind": "work_item", "rubric_ref": "r.md"}, args{"verdict": "pass", "metrics_json": `{"ms":3}`}, `"ms":3`},
	} {
		c.ask["id"], c.answer["id"], c.answer["kind"] = id, id, c.ask["kind"]
		ann("dits_work_ask", c.ask)
		got := inbox()
		require.Len(t, got.Inbox, 1)
		assert.Equal(t, c.ask["kind"], got.Inbox[0].Kind)
		assert.Equal(t, c.ask["text"], got.Inbox[0].Text)
		c.answer["ref"] = got.Inbox[0].Ref
		assert.Contains(t, bob("dits_work_answer", c.answer), c.result)
		assert.Empty(t, inbox().Inbox)
	}

	// What does not fit is refused.
	assert.Contains(t, annFails("dits_work_ask", args{"id": id, "kind": "plan", "text": "x", "to": "bob"}), "plan is required and to does not apply")
	assert.Contains(t, annFails("dits_work_ask", args{"id": id, "kind": "nonsense", "text": "x"}), "eval, handoff, plan, review")
	ann("dits_work_ask", args{"id": id, "kind": "plan", "text": "short", "plan": "long", "to": "", "subject": ""}) // left out
	assert.Contains(t, bobFails("dits_work_answer", args{"id": id, "kind": "plan", "verdict": "pass"}), "accept or reject")
	assert.Contains(t, bobFails("dits_work_answer", args{"id": id, "kind": "plan", "verdict": "reject"}), "say why")
	assert.Contains(t, bobFails("dits_work_answer", args{"id": id, "kind": "eval", "verdict": "good"}), "pass, fail or partial")
}

func TestToolsThatDoSeveralThings(t *testing.T) {
	root := newProject(t)
	ok, fails := agentTools(t, root, "ann")
	const id = "TEST-1"
	ok("dits_work_create", args{"title": "x"})

	got := ok("dits_work_update", args{"id": id, "priority": "high", "assign": "me", "status": "in_progress"})
	assert.Contains(t, got, `"Priority":"high"`)
	assert.Contains(t, got, `"Status":"in_progress"`)
	assert.Contains(t, got, `"Assignees":["actor_`)
	assert.Contains(t, fails("dits_work_update", args{"id": id}), "nothing was done")
	assert.Contains(t, fails("dits_work_update", args{"id": id, "priority": "low", "status": "nonsense"}), "already changed: priority")
	ok("dits_work_update", args{"id": id, "status": "open"})

	ok("dits_work_lease", args{"id": id})
	ok("dits_work_lease", args{"id": id, "action": "renew", "duration_secs": 1200})
	assert.Contains(t, fails("dits_work_lease", args{"id": id, "duration_secs": 1200}), "duration_secs does not apply")
	assert.Contains(t, fails("dits_work_lease", args{"action": "renew"}), "id is required")
	assert.Contains(t, fails("dits_work_lease", args{"id": id, "kind": "task"}), "kind does not apply")
	assert.NotContains(t, ok("dits_work_lease", args{"id": id, "action": "release"}), "LeaseHolder")

	assert.Contains(t, ok("dits_work_block", args{"id": id, "reason": "r"}), `"Blocked":true`)
	assert.Contains(t, ok("dits_work_block", args{"id": id, "blocked": false}), `"Blocked":false`)
	assert.Contains(t, fails("dits_work_block", args{"id": id}), "reason is required")

	file := filepath.Join(root, "f.txt")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
	var attached struct{ ArtifactID string }
	require.NoError(t, json.Unmarshal([]byte(ok("dits_work_attach", args{"id": id, "path": file, "role": "evidence"})), &attached))
	ok("dits_work_note", args{"id": id, "text": "a comment"})
	ok("dits_work_note", args{"id": id, "text": "a fact", "kind": "observation"})
	assert.Contains(t, ok("dits_work_note", args{"id": id, "text": "a conclusion", "kind": "finding", "evidence": []string{"f.txt"}}), `"EvidenceRefs":["sha256:`)
	assert.Contains(t, fails("dits_work_note", args{"id": id, "text": "x", "confidence": 0.9}), "confidence does not apply")
	assert.Contains(t, ok("dits_work_note", args{"id": id, "text": "wrong", "kind": "retraction"}), `"Retracted":true`)

	assert.Contains(t, ok("dits_work_outcome", args{"id": id, "decision": "retain", "subject_kind": "artifact", "subject": attached.ArtifactID}), `"retained"`)
	assert.Contains(t, ok("dits_work_outcome", args{"id": id, "decision": "discard", "subject_kind": "artifact", "subject": attached.ArtifactID}), `"discarded"`)
	assert.Contains(t, ok("dits_work_close", args{"id": id}), `"Status":"closed"`)
	assert.Contains(t, ok("dits_work_close", args{"id": id, "reopen": true}), `"Status":"open"`)
	assert.Contains(t, ok("dits_project_show", nil), `"work_kinds"`)
	assert.Contains(t, ok("dits_work_events", args{"id": id, "type": "work.commented"}), "a comment")
}

// Skills and agents name tools: a wrong name would leave an agent without it.
func TestDocsNameToolsThatExist(t *testing.T) {
	tools := NewServer(Config{}).ListTools()
	name := regexp.MustCompile(`dits_[a-z_]+[a-z]`)
	files, err := filepath.Glob("../../integrations/claude-code/*/*.md")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, f := range append(files, "../../integrations/claude-code/README.md", "instructions.go", "tools.go", "../../docs/claude-code-verification.md") {
		data, err := os.ReadFile(f)
		require.NoError(t, err)
		for _, n := range name.FindAllString(strings.ReplaceAll(string(data), "mcp__dits__", ""), -1) {
			if tools[n] == nil {
				t.Errorf("%s: there is no tool %s", f, n)
			}
		}
	}
	readme, err := os.ReadFile("../../integrations/claude-code/README.md")
	require.NoError(t, err)
	for n := range tools {
		if !strings.Contains(string(readme), "`"+n+"`") {
			t.Errorf("the README does not list %s", n)
		}
	}
}

func TestLeaseWaits(t *testing.T) {
	leaseWait = time.Second
	t.Cleanup(func() { leaseWait = 45 * time.Second })
	root := newProject(t)
	ann, annFails := agentTools(t, root, "ann")
	bob, _ := agentTools(t, root, "bob")
	next := args{"next": true, "wait": true}

	const allDone = `{"all_done":true,"leased":false,"message":"Stop: there is no unfinished work, so nothing to wait for."}`
	assert.Equal(t, allDone, bob("dits_work_lease", next))
	ann("dits_work_create", args{"title": "A"})
	ann("dits_work_create", args{"title": "B", "depends_on": []string{"TEST-1"}})
	ann("dits_work_lease", args{"next": true})
	assert.Contains(t, bob("dits_work_lease", args{"next": true}), "Set wait")
	out := bob("dits_work_lease", next)
	assert.Contains(t, out, `"all_done":false,"in_progress":["TEST-1 in progress by ann until `)
	assert.Contains(t, out, `"leased":false,"message":"Nothing yet: waited 1s, but nothing is free now: 1 leased, 1 waiting for something. Call this again`)
	assert.Contains(t, annFails("dits_work_lease", next), "you still hold the lease") // to be acted on
	assert.Contains(t, annFails("dits_work_lease", args{"id": "TEST-2", "wait": true}), "wait does not apply")

	leaseWait = 30 * time.Second
	got := make(chan string)
	go func() { got <- bob("dits_work_lease", next) }()
	time.Sleep(300 * time.Millisecond)
	ann("dits_work_complete", args{"id": "TEST-1"})
	select {
	case out := <-got:
		assert.Contains(t, out, `"SharedID":"TEST-2"`)
	case <-time.After(15 * time.Second):
		t.Fatal("still waiting after the item became free")
	}
}

// An item leased for a client that is gone would be stuck until the lease ends.
func TestWaitingEndsWithTheClient(t *testing.T) {
	root := newProject(t)
	ann, _ := agentTools(t, root, "ann")
	ann("dits_work_create", args{"title": "A"})
	ann("dits_work_lease", args{"id": "TEST-1"})

	in, client := io.Pipe()
	done := make(chan error)
	go func() { done <- serve(context.Background(), Config{ProjectRoot: root, Agent: "bob"}, in, io.Discard) }()
	for _, msg := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"x","version":"0"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"dits_work_lease","arguments":{"next":true,"wait":true}}}`,
	} {
		_, err := io.WriteString(client, msg+"\n")
		require.NoError(t, err)
	}
	time.Sleep(500 * time.Millisecond)
	client.Close()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the server still waits for work, for nobody")
	}
	ann("dits_work_lease", args{"id": "TEST-1", "action": "release"})
	assert.NotContains(t, ann("dits_work_show", args{"id": "TEST-1"}), `"LeaseHolder":"`)
}

// Lists were most of what agents read, as each item came with its history.
func TestListIsShort(t *testing.T) {
	root := newProject(t)
	ann, _ := agentTools(t, root, "ann")
	bob, _ := agentTools(t, root, "bob")
	bob("dits_work_inbox", nil) // now ann knows bob
	ann("dits_work_create", args{"title": "A", "body": "Long story", "priority": "high"})
	ann("dits_work_create", args{"title": "B", "depends_on": []string{"TEST-1"}})
	ann("dits_work_update", args{"id": "TEST-2", "assign": "bob"})
	assert.Equal(t, `[{"Kind":"task","Note":"1 other item waits for this","Priority":"high","Ready":true,"SharedID":"TEST-1","Status":"open","Title":"A"}]`,
		ann("dits_work_list", args{"ready": true}))
	bob("dits_work_lease", args{"id": "TEST-1"})
	out := ann("dits_work_list", nil)
	assert.Contains(t, out, `"Note":"in progress by bob until `)
	assert.Contains(t, out, `{"Assignees":["bob"],"Kind":"task","Note":"waits for TEST-1","Priority":"medium","Ready":false,"SharedID":"TEST-2","Status":"open","Title":"B"}`)
	assert.NotContains(t, out, "Long story")
	assert.Contains(t, ann("dits_work_show", args{"id": "TEST-1"}), "Long story")
}

func TestEmptyListSaysWhy(t *testing.T) {
	root := newProject(t)
	ann, _ := agentTools(t, root, "ann")
	ready := args{"ready": true}
	assert.Contains(t, ann("dits_work_list", ready), "no items yet")
	ann("dits_work_create", args{"title": "A"})
	ann("dits_work_create", args{"title": "B", "depends_on": []string{"TEST-1"}})
	ann("dits_work_lease", args{"id": "TEST-1"})
	out := ann("dits_work_list", ready)
	assert.True(t, strings.HasPrefix(out, "[]"), out)
	assert.Contains(t, out, "unfinished work, but nothing is free now: 1 leased, 1 waiting for something")
	assert.Contains(t, ann("dits_work_list", args{"ready": true, "kind": "decision"}), "no unfinished work of kind decision")
	assert.Contains(t, ann("dits_work_list", args{"blocked": true}), "No item fits")
	ann("dits_work_complete", args{"id": "TEST-1"})
	assert.NotContains(t, ann("dits_work_list", ready), "unfinished")
	ann("dits_work_lease", args{"id": "TEST-2"})
	ann("dits_work_complete", args{"id": "TEST-2"})
	for _, a := range []args{ready, nil} {
		assert.Contains(t, ann("dits_work_list", a), "All done")
	}
}
