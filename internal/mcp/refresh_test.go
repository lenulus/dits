package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lenulus/dits/internal/logging"
	"github.com/lenulus/dits/internal/project"
	"github.com/lenulus/dits/internal/server"
	"github.com/lenulus/dits/internal/workops"
	mcpgo "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// The tools that show items get the latest from the server first, and say so if
// they cannot.
func TestShowingItemsSyncsFirst(t *testing.T) {
	ctx := context.Background()
	open := func() (*workops.WorkOps, string) {
		root := t.TempDir()
		proj, err := project.Init(root, "ACME")
		require.NoError(t, err)
		w := &workops.WorkOps{Proj: proj}
		w.SetLogger(logging.Discard())
		t.Cleanup(func() { w.Shutdown() })
		return w, root
	}
	hub, _ := open()
	ts := httptest.NewServer(server.New(hub.Proj.DB, hub.Proj.Blobs, logging.Discard()))
	defer ts.Close()
	other, _ := open()
	here, root := open()
	_, err := here.Sync(ctx, ts.URL)
	require.NoError(t, err)

	cli, err := mcpgo.NewInProcessClient(NewServer(Config{ProjectRoot: root}))
	require.NoError(t, err)
	defer cli.Close()
	require.NoError(t, cli.Start(ctx))
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	_, err = cli.Initialize(ctx, initReq)
	require.NoError(t, err)
	call := func(tool string, args map[string]any) string {
		req := mcp.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = tool, args
		res, err := cli.CallTool(ctx, req)
		require.NoError(t, err)
		var text []string
		for _, c := range res.Content {
			if c, ok := c.(mcp.TextContent); ok {
				text = append(text, c.Text)
			}
		}
		return strings.Join(text, "\n")
	}

	for _, tool := range []string{"dits_work_list", "dits_work_show", "dits_work_inbox"} {
		made, err := other.CreateWorkItem(ctx, "task", "For "+tool, "", nil)
		require.NoError(t, err)
		_, err = other.Handoff(ctx, made.WorkItem.ID, here.ActorID(), "Please")
		require.NoError(t, err)
		_, err = other.Sync(ctx, ts.URL)
		require.NoError(t, err)
		args := map[string]any{}
		if tool == "dits_work_show" {
			args["id"] = string(made.WorkItem.ID)
		}
		require.Contains(t, call(tool, args), "For "+tool)
	}
	// Everything there is was handed to this actor.
	require.Contains(t, call("dits_work_lease", map[string]any{"next": true}), "For dits_work_list")
	require.Contains(t, call("dits_work_lease", map[string]any{"next": true}), "you still hold the lease")
	require.Contains(t, call("dits_work_lease", map[string]any{"next": true, "id": "ACME-1"}), "not both")
	// Agents synced after every item, although that had just been done.
	require.Contains(t, call("dits_work_complete", map[string]any{"id": "ACME-1"}), "closed. Others can see this now")
	onHub, err := hub.Proj.DB.GetWorkItemBySharedID(ctx, "ACME-1")
	require.NoError(t, err)
	require.Equal(t, "closed", onHub.Status)
	call("dits_work_lease", map[string]any{"next": true})
	ts.Close()
	require.Contains(t, call("dits_work_list", nil), "may be out of date")
	out := call("dits_work_complete", map[string]any{"id": "ACME-2"})
	require.Contains(t, out, "The item is closed.")
	require.NotContains(t, out, "can see this now")
	require.Contains(t, out, "others do not see it yet")

	// Do not send an agent home because the server is down.
	call("dits_work_lease", map[string]any{"id": "ACME-3", "offline": true})
	call("dits_work_complete", map[string]any{"id": "ACME-3"})
	for _, args := range []map[string]any{nil, {"ready": true}} {
		out = call("dits_work_list", args)
		require.Contains(t, out, "there may be some: the server could not be reached")
		require.NotContains(t, out, "All done")
	}
}

// The server may grant a lease just as the caller gives up.
func TestLeaseGrantedTooLateIsGivenBack(t *testing.T) {
	ctx, giveUp := context.WithCancel(context.Background())
	defer giveUp()
	open := func() *workops.WorkOps {
		proj, err := project.Init(t.TempDir(), "TEST")
		require.NoError(t, err)
		w := &workops.WorkOps{Proj: proj}
		w.SetLogger(logging.Discard())
		t.Cleanup(func() { w.Shutdown() })
		return w
	}
	hub := open()
	handler := server.New(hub.Proj.DB, hub.Proj.Blobs, logging.Discard())
	waiting := false
	ts := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if waiting && strings.HasSuffix(r.URL.Path, "/claim") {
			giveUp()
		}
		handler.ServeHTTP(rw, r)
	}))
	defer ts.Close()
	here := open()
	made, err := here.CreateWorkItem(ctx, "task", "A", "", nil)
	require.NoError(t, err)
	id := made.WorkItem.ID
	_, err = here.Block(ctx, id, "not yet")
	require.NoError(t, err)
	_, err = here.Sync(ctx, ts.URL)
	require.NoError(t, err)
	here.Proj.Config.ServerURL = ts.URL
	here.OnWait = func(time.Duration) {
		waiting = true
		_, err := here.Unblock(context.Background(), id, "")
		require.NoError(t, err)
	}
	_, err = here.LeaseNext(ctx, "", false, 20*time.Second)
	require.ErrorIs(t, err, context.Canceled)
	wi, err := hub.Proj.DB.GetWorkItem(context.Background(), id)
	require.NoError(t, err)
	require.Len(t, wi.Attempts, 1, "the lease was not granted, so this tests nothing")
	require.Nil(t, wi.LeaseHolder)
	require.Nil(t, wi.CurrentAttempt)
}
