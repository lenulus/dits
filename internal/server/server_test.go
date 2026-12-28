package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lenulus/dits/internal/blob"
	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/server"
	"github.com/lenulus/dits/internal/store/sqlite"
	dsync "github.com/lenulus/dits/internal/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"log/slog"
)

func setupServer(t *testing.T) (*server.Server, *sqlite.Store) {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	meta := domain.DefaultMetaConfig("TEST")
	require.NoError(t, db.SaveMeta(context.Background(), &meta))

	blobs, err := blob.NewFSStore(filepath.Join(dir, "blobs"))
	require.NoError(t, err)

	srv := server.New(db, blobs, slog.Default())
	return srv, db
}

func seedWorkItem(t *testing.T, db *sqlite.Store, id domain.WorkItemID, title, kind string, actor domain.ActorID, ts time.Time) {
	t.Helper()
	ctx := context.Background()
	evt := domain.Event{
		ID:         domain.NewEventID(),
		WorkItemID: id,
		Type:       domain.EventWorkCreated,
		ActorID:    actor,
		Timestamp:  ts,
		Payload:    domain.MustMarshalPayload(domain.WorkCreatedPayload{Title: title, Kind: kind}),
	}
	require.NoError(t, db.AppendEvents(ctx, []domain.Event{evt}))

	events, _ := db.GetEventsForWorkItem(ctx, id)
	ordered := domain.CausalOrder(events)
	wi, err := domain.Reduce(ordered)
	require.NoError(t, err)
	require.NoError(t, db.UpsertWorkItem(ctx, wi))
}

func appendEvent(t *testing.T, db *sqlite.Store, wiID domain.WorkItemID, evt domain.Event) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, db.AppendEvents(ctx, []domain.Event{evt}))

	events, _ := db.GetEventsForWorkItem(ctx, wiID)
	ordered := domain.CausalOrder(events)
	wi, err := domain.Reduce(ordered)
	require.NoError(t, err)

	existing, _ := db.GetWorkItem(ctx, wiID)
	if existing != nil && existing.SharedID != "" {
		wi.SharedID = existing.SharedID
	}
	require.NoError(t, db.UpsertWorkItem(ctx, wi))
}

func getJSON(t *testing.T, srv *server.Server, path string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "GET %s returned %d: %s", path, w.Code, w.Body.String())

	var result map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	return result
}

func TestV2_ListWorkItems(t *testing.T) {
	srv, db := setupServer(t)
	t0 := time.Now().UTC().Truncate(time.Second)

	seedWorkItem(t, db, "wrk_001", "Task one", "task", "actor_a", t0)
	seedWorkItem(t, db, "wrk_002", "Bug report", "issue", "actor_b", t0.Add(time.Minute))

	result := getJSON(t, srv, "/api/v2/work")
	assert.Equal(t, float64(2), result["count"])

	// Filter by kind
	result = getJSON(t, srv, "/api/v2/work?kind=issue")
	assert.Equal(t, float64(1), result["count"])
}

func TestV2_GetWorkItem(t *testing.T) {
	srv, db := setupServer(t)
	t0 := time.Now().UTC().Truncate(time.Second)

	seedWorkItem(t, db, "wrk_001", "My task", "task", "actor_a", t0)

	result := getJSON(t, srv, "/api/v2/work/wrk_001")
	assert.Equal(t, "wrk_001", result["ID"])
	assert.Equal(t, "My task", result["Title"])
}

func TestV2_GetWorkItem_NotFound(t *testing.T) {
	srv, _ := setupServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v2/work/wrk_nonexistent", nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestV2_ReadyFilter(t *testing.T) {
	srv, db := setupServer(t)
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Second)

	// Create 3 work items: one open, one blocked, one leased
	seedWorkItem(t, db, "wrk_open", "Open task", "task", "actor_a", t0)
	seedWorkItem(t, db, "wrk_blocked", "Blocked task", "task", "actor_a", t0.Add(time.Minute))
	seedWorkItem(t, db, "wrk_leased", "Leased task", "task", "actor_a", t0.Add(2*time.Minute))

	// Block one
	heads, _ := db.GetHeads(ctx, "wrk_blocked")
	appendEvent(t, db, "wrk_blocked", domain.Event{
		ID: domain.NewEventID(), WorkItemID: "wrk_blocked", Type: domain.EventWorkBlocked,
		ParentEventIDs: heads, ActorID: "actor_a", Timestamp: t0.Add(3 * time.Minute),
		Payload: domain.MustMarshalPayload(domain.BlockedPayload{Reason: "dependency"}),
	})

	// Lease one
	heads, _ = db.GetHeads(ctx, "wrk_leased")
	appendEvent(t, db, "wrk_leased", domain.Event{
		ID: domain.NewEventID(), WorkItemID: "wrk_leased", Type: domain.EventWorkLeased,
		ParentEventIDs: heads, ActorID: "actor_b", Timestamp: t0.Add(4 * time.Minute),
		Payload: domain.MustMarshalPayload(domain.LeasedPayload{
			LeaseID: "lea_001", LeaseDurationSec: 300,
			LeaseExpiresAt: t0.Add(9 * time.Minute), Generation: 1,
		}),
	})

	// ready=true should only return the open, unblocked, unleased item
	result := getJSON(t, srv, "/api/v2/work?ready=true")
	count := result["count"].(float64)
	assert.Equal(t, float64(1), count)

	items := result["work_items"].([]any)
	wi := items[0].(map[string]any)
	assert.Equal(t, "wrk_open", wi["ID"])
}

func TestV2_BlockedFilter(t *testing.T) {
	srv, db := setupServer(t)
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Second)

	seedWorkItem(t, db, "wrk_001", "Normal", "task", "actor_a", t0)
	seedWorkItem(t, db, "wrk_002", "Blocked", "task", "actor_a", t0.Add(time.Minute))

	heads, _ := db.GetHeads(ctx, "wrk_002")
	appendEvent(t, db, "wrk_002", domain.Event{
		ID: domain.NewEventID(), WorkItemID: "wrk_002", Type: domain.EventWorkBlocked,
		ParentEventIDs: heads, ActorID: "actor_a", Timestamp: t0.Add(2 * time.Minute),
		Payload: domain.MustMarshalPayload(domain.BlockedPayload{Reason: "waiting"}),
	})

	result := getJSON(t, srv, "/api/v2/work?blocked=true")
	assert.Equal(t, float64(1), result["count"])
}

func TestV2_ClaimedByFilter(t *testing.T) {
	srv, db := setupServer(t)
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Second)

	seedWorkItem(t, db, "wrk_001", "Task", "execution", "actor_a", t0)

	heads, _ := db.GetHeads(ctx, "wrk_001")
	appendEvent(t, db, "wrk_001", domain.Event{
		ID: domain.NewEventID(), WorkItemID: "wrk_001", Type: domain.EventWorkLeased,
		ParentEventIDs: heads, ActorID: "actor_agent", Timestamp: t0.Add(time.Minute),
		Payload: domain.MustMarshalPayload(domain.LeasedPayload{
			LeaseID: "lea_001", LeaseDurationSec: 300,
			LeaseExpiresAt: t0.Add(6 * time.Minute), Generation: 1,
		}),
	})

	result := getJSON(t, srv, "/api/v2/work?claimed_by=actor_agent")
	assert.Equal(t, float64(1), result["count"])

	result = getJSON(t, srv, "/api/v2/work?claimed_by=actor_nobody")
	assert.Equal(t, float64(0), result["count"])
}

func TestV2_WorkItemEvents(t *testing.T) {
	srv, db := setupServer(t)
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Second)

	seedWorkItem(t, db, "wrk_001", "Task", "task", "actor_a", t0)

	heads, _ := db.GetHeads(ctx, "wrk_001")
	appendEvent(t, db, "wrk_001", domain.Event{
		ID: domain.NewEventID(), WorkItemID: "wrk_001", Type: domain.EventWorkCommented,
		ParentEventIDs: heads, ActorID: "actor_a", Timestamp: t0.Add(time.Minute),
		Payload: domain.MustMarshalPayload(domain.CommentPayload{Body: "hello"}),
	})

	result := getJSON(t, srv, "/api/v2/work/wrk_001/events")
	assert.Equal(t, float64(2), result["count"]) // created + commented

	// Filter by type
	result = getJSON(t, srv, "/api/v2/work/wrk_001/events?type=work.commented")
	assert.Equal(t, float64(1), result["count"])
}

func TestV2_WorkItemArtifacts(t *testing.T) {
	srv, db := setupServer(t)
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Second)

	seedWorkItem(t, db, "wrk_001", "Investigation", "investigation", "actor_a", t0)

	heads, _ := db.GetHeads(ctx, "wrk_001")
	appendEvent(t, db, "wrk_001", domain.Event{
		ID: domain.NewEventID(), WorkItemID: "wrk_001", Type: domain.EventWorkArtifactAdded,
		ParentEventIDs: heads, ActorID: "actor_a", Timestamp: t0.Add(time.Minute),
		Payload: domain.MustMarshalPayload(domain.ArtifactAddedPayload{
			ArtifactID: "art_001", ContentHash: "sha256:abc", Filename: "log.txt",
			MimeType: "text/plain", SizeBytes: 100, ArtifactType: "log", SemanticRole: "evidence",
		}),
	})

	result := getJSON(t, srv, "/api/v2/work/wrk_001/artifacts")
	assert.Equal(t, float64(1), result["count"])

	// Filter by type
	result = getJSON(t, srv, "/api/v2/work/wrk_001/artifacts?type=log")
	assert.Equal(t, float64(1), result["count"])

	result = getJSON(t, srv, "/api/v2/work/wrk_001/artifacts?type=patch")
	assert.Equal(t, float64(0), result["count"])

	// Filter by role
	result = getJSON(t, srv, "/api/v2/work/wrk_001/artifacts?role=evidence")
	assert.Equal(t, float64(1), result["count"])
}

func TestV2_WorkItemAttempts(t *testing.T) {
	srv, db := setupServer(t)
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Second)

	seedWorkItem(t, db, "wrk_001", "Execution", "execution", "actor_a", t0)

	heads, _ := db.GetHeads(ctx, "wrk_001")
	appendEvent(t, db, "wrk_001", domain.Event{
		ID: domain.NewEventID(), WorkItemID: "wrk_001", Type: domain.EventWorkExecutionStarted,
		ParentEventIDs: heads, ActorID: "actor_agent", Timestamp: t0.Add(time.Minute),
		Payload: domain.MustMarshalPayload(domain.ExecutionStartedPayload{AttemptID: "atp_001"}),
	})

	result := getJSON(t, srv, "/api/v2/work/wrk_001/attempts")
	assert.Equal(t, float64(1), result["count"])
}

func TestV2_WorkItemCheckpoints(t *testing.T) {
	srv, db := setupServer(t)
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Second)

	seedWorkItem(t, db, "wrk_001", "Execution", "execution", "actor_a", t0)

	heads, _ := db.GetHeads(ctx, "wrk_001")
	appendEvent(t, db, "wrk_001", domain.Event{
		ID: domain.NewEventID(), WorkItemID: "wrk_001", Type: domain.EventWorkExecutionStarted,
		ParentEventIDs: heads, ActorID: "actor_agent", Timestamp: t0.Add(time.Minute),
		Payload: domain.MustMarshalPayload(domain.ExecutionStartedPayload{AttemptID: "atp_001"}),
	})

	heads, _ = db.GetHeads(ctx, "wrk_001")
	appendEvent(t, db, "wrk_001", domain.Event{
		ID: domain.NewEventID(), WorkItemID: "wrk_001", Type: domain.EventWorkCheckpointed,
		ParentEventIDs: heads, ActorID: "actor_agent", Timestamp: t0.Add(2 * time.Minute),
		Payload: domain.MustMarshalPayload(domain.CheckpointedPayload{
			AttemptID: "atp_001", Summary: "Step 1", Progress: 0.5,
		}),
	})

	result := getJSON(t, srv, "/api/v2/work/wrk_001/checkpoints")
	assert.Equal(t, float64(1), result["count"])

	// Filter by attempt_id
	result = getJSON(t, srv, "/api/v2/work/wrk_001/checkpoints?attempt_id=atp_001")
	assert.Equal(t, float64(1), result["count"])

	result = getJSON(t, srv, "/api/v2/work/wrk_001/checkpoints?attempt_id=atp_nonexistent")
	assert.Equal(t, float64(0), result["count"])
}

func TestV2_ListEvents(t *testing.T) {
	srv, db := setupServer(t)
	t0 := time.Now().UTC().Truncate(time.Second)

	seedWorkItem(t, db, "wrk_001", "Task A", "task", "actor_a", t0)
	seedWorkItem(t, db, "wrk_002", "Task B", "task", "actor_b", t0.Add(time.Minute))

	result := getJSON(t, srv, "/api/v2/events")
	assert.Equal(t, float64(2), result["count"])

	// Filter by actor
	result = getJSON(t, srv, "/api/v2/events?actor_id=actor_a")
	assert.Equal(t, float64(1), result["count"])

	// Filter by type
	result = getJSON(t, srv, "/api/v2/events?type=work.created")
	assert.Equal(t, float64(2), result["count"])
}

func TestV2_Meta(t *testing.T) {
	srv, _ := setupServer(t)

	result := getJSON(t, srv, "/api/v2/meta")
	assert.Equal(t, "TEST", result["project_key"])
	assert.Equal(t, float64(1), result["version"])
}

func TestV2_Health(t *testing.T) {
	srv, _ := setupServer(t)
	result := getJSON(t, srv, "/api/v1/health")
	assert.Equal(t, "ok", result["status"])
}

func TestV1_BlobCheckUploadDownload(t *testing.T) {
	srv, _ := setupServer(t)

	// Check — nothing exists yet.
	checkBody := `{"hashes":["sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/blobs/check", strings.NewReader(checkBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var checkResp map[string]any
	json.Unmarshal(w.Body.Bytes(), &checkResp)
	missing := checkResp["missing"].([]any)
	assert.Len(t, missing, 1)

	// Upload — empty file hash.
	hash := "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	req = httptest.NewRequest(http.MethodPut, "/api/v1/blobs/"+hash, strings.NewReader(""))
	req.Header.Set("Content-Type", "application/octet-stream")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	// Download.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/blobs/"+hash, nil)
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	// Download non-existent.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/blobs/sha256:"+strings.Repeat("0", 64), nil)
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestV1_SyncHandler(t *testing.T) {
	srv, _ := setupServer(t)

	syncBody := `{"node_id":"node_test","project_key":"TEST","heads":[],"events":[],"meta_version":1}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sync", strings.NewReader(syncBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var resp map[string]any
	json.Unmarshal(w.Body.Bytes(), &resp)
	// Response should contain events key (may be null/empty).
	_, hasEvents := resp["events"]
	assert.True(t, hasEvents, "sync response should contain events field")
}

func TestV1_SyncHandler_InvalidJSON(t *testing.T) {
	srv, _ := setupServer(t)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/sync", strings.NewReader("not json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestV2_ArtifactRoleFilter(t *testing.T) {
	srv, db := setupServer(t)
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Second)

	seedWorkItem(t, db, "wrk_001", "Investigation", "investigation", "actor_a", t0)

	// Add two artifacts with different roles.
	heads, _ := db.GetHeads(ctx, "wrk_001")
	appendEvent(t, db, "wrk_001", domain.Event{
		ID: domain.NewEventID(), WorkItemID: "wrk_001", Type: domain.EventWorkArtifactAdded,
		ParentEventIDs: heads, ActorID: "actor_a", Timestamp: t0.Add(time.Minute),
		Payload: domain.MustMarshalPayload(domain.ArtifactAddedPayload{
			ArtifactID: "art_001", ContentHash: "sha256:aaa", Filename: "trace.json",
			MimeType: "application/json", SizeBytes: 100, ArtifactType: "trace", SemanticRole: "evidence",
		}),
	})

	heads, _ = db.GetHeads(ctx, "wrk_001")
	appendEvent(t, db, "wrk_001", domain.Event{
		ID: domain.NewEventID(), WorkItemID: "wrk_001", Type: domain.EventWorkArtifactAdded,
		ParentEventIDs: heads, ActorID: "actor_a", Timestamp: t0.Add(2 * time.Minute),
		Payload: domain.MustMarshalPayload(domain.ArtifactAddedPayload{
			ArtifactID: "art_002", ContentHash: "sha256:bbb", Filename: "plan.md",
			MimeType: "text/markdown", SizeBytes: 200, ArtifactType: "plan", SemanticRole: "proposal",
		}),
	})

	// All artifacts.
	result := getJSON(t, srv, "/api/v2/work/wrk_001/artifacts")
	assert.Equal(t, float64(2), result["count"])

	// Filter by role.
	result = getJSON(t, srv, "/api/v2/work/wrk_001/artifacts?role=evidence")
	assert.Equal(t, float64(1), result["count"])

	result = getJSON(t, srv, "/api/v2/work/wrk_001/artifacts?role=proposal")
	assert.Equal(t, float64(1), result["count"])
}

func TestE2E_TwoClientSyncViaHTTP(t *testing.T) {
	// Server setup.
	dir := t.TempDir()
	serverDB, err := sqlite.Open(filepath.Join(dir, "server.db"))
	require.NoError(t, err)
	defer serverDB.Close()
	meta := domain.DefaultMetaConfig("E2E")
	require.NoError(t, serverDB.SaveMeta(context.Background(), &meta))
	blobs, _ := blob.NewFSStore(filepath.Join(dir, "server-blobs"))
	srv := server.New(serverDB, blobs, slog.Default())
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Client A setup.
	clientADB, err := sqlite.Open(filepath.Join(dir, "clientA.db"))
	require.NoError(t, err)
	defer clientADB.Close()
	require.NoError(t, clientADB.SaveMeta(context.Background(), &meta))

	// Client B setup.
	clientBDB, err := sqlite.Open(filepath.Join(dir, "clientB.db"))
	require.NoError(t, err)
	defer clientBDB.Close()
	require.NoError(t, clientBDB.SaveMeta(context.Background(), &meta))

	ctx := context.Background()
	nodeA := domain.NodeID("client-A")
	nodeB := domain.NodeID("client-B")
	serverNode := domain.NodeID("server")
	t0 := time.Now().UTC().Truncate(time.Second)

	// Client A: create work item locally.
	wiID := domain.WorkItemID("wrk_e2e_001")
	evt := domain.Event{
		ID: domain.NewEventID(), WorkItemID: wiID, Type: domain.EventWorkCreated,
		ActorID: "actor_a", Timestamp: t0,
		Payload: domain.MustMarshalPayload(domain.WorkCreatedPayload{Title: "E2E test", Kind: "task"}),
	}
	require.NoError(t, clientADB.AppendEvents(ctx, []domain.Event{evt}))
	// Materialize locally.
	events, _ := clientADB.GetEventsForWorkItem(ctx, wiID)
	wi, _ := domain.Reduce(domain.CausalOrder(events))
	clientADB.UpsertWorkItem(ctx, wi)

	// Client A syncs to server via HTTP.
	engineA := dsync.NewEngine(clientADB)
	reqA, err := engineA.BuildSyncRequest(ctx, nodeA, "E2E", serverNode)
	require.NoError(t, err)
	assert.Len(t, reqA.Events, 1)

	respA := syncHTTP(t, ts.URL, reqA)
	require.NoError(t, engineA.ApplySync(ctx, respA, serverNode))

	// Verify server has the work item.
	serverWI, _ := serverDB.GetWorkItem(ctx, wiID)
	require.NotNil(t, serverWI)
	assert.Equal(t, "E2E test", serverWI.Title)
	assert.NotEmpty(t, serverWI.SharedID) // server assigned shared ID

	// Client B syncs from server — gets A's work item.
	engineB := dsync.NewEngine(clientBDB)
	reqB, _ := engineB.BuildSyncRequest(ctx, nodeB, "E2E", serverNode)
	respB := syncHTTP(t, ts.URL, reqB)
	require.NoError(t, engineB.ApplySync(ctx, respB, serverNode))

	wiB, _ := clientBDB.GetWorkItem(ctx, wiID)
	require.NotNil(t, wiB)
	assert.Equal(t, "E2E test", wiB.Title)
	assert.NotEmpty(t, wiB.SharedID) // shared ID propagated

	// Client B adds a comment.
	headsB, _ := clientBDB.GetHeads(ctx, wiID)
	commentEvt := domain.Event{
		ID: domain.NewEventID(), WorkItemID: wiID, Type: domain.EventWorkCommented,
		ParentEventIDs: headsB, ActorID: "actor_b", Timestamp: t0.Add(time.Minute),
		Payload: domain.MustMarshalPayload(domain.CommentPayload{Body: "Hello from B"}),
	}
	require.NoError(t, clientBDB.AppendEvents(ctx, []domain.Event{commentEvt}))
	events, _ = clientBDB.GetEventsForWorkItem(ctx, wiID)
	wi, _ = domain.Reduce(domain.CausalOrder(events))
	wi.SharedID = wiB.SharedID
	clientBDB.UpsertWorkItem(ctx, wi)

	// Client B syncs comment to server.
	reqB2, _ := engineB.BuildSyncRequest(ctx, nodeB, "E2E", serverNode)
	assert.Len(t, reqB2.Events, 1)
	respB2 := syncHTTP(t, ts.URL, reqB2)
	require.NoError(t, engineB.ApplySync(ctx, respB2, serverNode))

	// Client A syncs — gets B's comment.
	reqA2, _ := engineA.BuildSyncRequest(ctx, nodeA, "E2E", serverNode)
	respA2 := syncHTTP(t, ts.URL, reqA2)
	assert.Len(t, respA2.Events, 1)
	require.NoError(t, engineA.ApplySync(ctx, respA2, serverNode))

	wiA, _ := clientADB.GetWorkItem(ctx, wiID)
	require.NotNil(t, wiA)
	require.Len(t, wiA.Comments, 1)
	assert.Equal(t, "Hello from B", wiA.Comments[0].Body)

	// Verify via v2 query API.
	result := getJSON(t, srv, "/api/v2/work/"+string(wiID))
	assert.Equal(t, "E2E test", result["Title"])
}

func syncHTTP(t *testing.T, serverURL string, req *dsync.SyncRequest) *dsync.SyncResponse {
	t.Helper()
	body, err := json.Marshal(req)
	require.NoError(t, err)

	resp, err := http.Post(serverURL+"/api/v1/sync", "application/json", strings.NewReader(string(body)))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var syncResp dsync.SyncResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&syncResp))
	return &syncResp
}

func TestV1_BlobsRefuseOtherPaths(t *testing.T) {
	srv, _ := setupServer(t)
	do := func(method, path, body string) int {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w.Code
	}
	for _, hash := range []string{"../../../../../../../../etc/passwd", "sha256:../../../../../../../../etc/passwd", "/etc/passwd", "sha256:abc", ""} {
		body, err := json.Marshal(map[string]any{"hashes": []string{hash}})
		require.NoError(t, err)
		assert.Equal(t, http.StatusBadRequest, do(http.MethodPost, "/api/v1/blobs/check", string(body)), hash)
		if hash != "" {
			assert.Equal(t, http.StatusBadRequest, do(http.MethodGet, "/api/v1/blobs/"+url.PathEscape(hash), ""), hash)
			assert.Equal(t, http.StatusBadRequest, do(http.MethodPut, "/api/v1/blobs/"+url.PathEscape(hash), "x"), hash)
		}
	}
}

func TestLimits(t *testing.T) {
	srv, _ := setupServer(t)
	for path, most := range map[string]int{"/api/v1/claim": 4 << 20, "/api/v1/blobs/check": 4 << 20, "/api/v1/sync": 64 << 20} {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"x":"`+strings.Repeat("a", most)+`"}`)))
		assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, path)
	}
	h := srv.HTTPServer("127.0.0.1:0")
	assert.NotZero(t, h.ReadHeaderTimeout)
	assert.NotZero(t, h.ReadTimeout)
	assert.NotZero(t, h.WriteTimeout)
	assert.NotZero(t, h.IdleTimeout)
}

func TestBrowserSignIn(t *testing.T) {
	srv, db := setupServer(t)
	srv.SetAuthToken("s3cret")
	seedWorkItem(t, db, "w1", "Private plans", "task", "actor_1", time.Now())
	do := func(method, path string, form url.Values, cookie *http.Cookie, header ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		if form != nil {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		if len(header) == 2 {
			r.Header.Set(header[0], header[1])
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	// Nothing about the project is shown before.
	for path, to := range map[string]string{"/": "/signin", "/items?q=a": "/signin?next=%2Fitems%3Fq%3Da", "/work/w1": "/signin?next=%2Fwork%2Fw1", "/work/w1/files/x": "/signin?next=%2Fwork%2Fw1%2Ffiles%2Fx", "/other": "/signin?next=%2Fother"} {
		w := do("GET", path, nil, nil)
		assert.Equal(t, 303, w.Code, path)
		assert.Equal(t, to, w.Header().Get("Location"))
		assert.NotContains(t, w.Body.String(), "Private")
	}
	assert.Equal(t, 200, do("GET", "/static/style.css", nil, nil).Code)
	w := do("GET", "/signin", nil, nil)
	assert.Equal(t, 200, w.Code)
	assert.NotContains(t, w.Body.String(), "TEST", "the project's key")

	w = do("POST", "/signin", url.Values{"token": {"wrong"}}, nil)
	assert.Equal(t, 401, w.Code)
	assert.Contains(t, w.Body.String(), "not this server's token")
	assert.Empty(t, w.Result().Cookies())

	w = do("POST", "/signin", url.Values{"token": {" s3cret\n"}, "next": {"/work/w1"}}, nil)
	assert.Equal(t, 303, w.Code)
	assert.Equal(t, "/work/w1", w.Header().Get("Location"))
	require.Len(t, w.Result().Cookies(), 1)
	cookie := w.Result().Cookies()[0]
	assert.True(t, cookie.HttpOnly)
	assert.False(t, cookie.Secure, "over plain HTTP it would be lost")
	assert.Equal(t, http.SameSiteLaxMode, cookie.SameSite)
	assert.NotContains(t, cookie.Value, "s3cret")

	assert.Contains(t, do("GET", "/work/w1", nil, cookie).Body.String(), "Private plans")
	assert.Contains(t, do("GET", "/", nil, nil, "Authorization", "Bearer s3cret").Body.String(), "Private plans", "the token itself works too")

	// The cookie is not good for the API, least of all for writing.
	assert.Equal(t, 401, do("GET", "/api/v2/work", nil, cookie).Code)
	assert.Equal(t, 401, do("POST", "/api/v1/sync", nil, cookie).Code)
	assert.Equal(t, 401, do("PUT", "/api/v1/blobs/sha256:00", nil, cookie).Code)

	w = do("POST", "/signin", url.Values{"token": {"s3cret"}}, nil, "X-Forwarded-Proto", "https")
	assert.True(t, w.Result().Cookies()[0].Secure)
	assert.Negative(t, do("POST", "/signout", nil, cookie).Result().Cookies()[0].MaxAge)

	srv.SetAuthToken("other")
	assert.Equal(t, 303, do("GET", "/", nil, cookie).Code, "a new token ends old sessions")
}

func TestSignInOnlyGoesOnToThisServer(t *testing.T) {
	srv, _ := setupServer(t)
	srv.SetAuthToken("s3cret")
	for next, to := range map[string]string{
		"/items?q=a": "/items?q=a", "": "/", "items": "/", "https://evil.example/": "/", "//evil.example": "/",
		"/\\evil.example": "/", "\\\\evil.example": "/", "/\t/evil.example": "/", "javascript:alert(1)": "/", "///evil.example": "/",
	} {
		r := httptest.NewRequest("POST", "/signin", strings.NewReader(url.Values{"token": {"s3cret"}, "next": {next}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		assert.Equal(t, to, w.Header().Get("Location"), next)
	}
}

func TestPagesNeedNoSignInWithoutToken(t *testing.T) {
	srv, _ := setupServer(t)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, 200, w.Code)
	assert.NotContains(t, w.Body.String(), "Sign out")
}
