package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lenulus/dits/internal/blob"
	"github.com/lenulus/dits/internal/crypto"
	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/server"
	"github.com/lenulus/dits/internal/store/sqlite"
	dsync "github.com/lenulus/dits/internal/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stream is what a listener gets: the ID of each message.
type stream struct {
	t    *testing.T
	ids  chan string
	stop func()
}

func listen(t *testing.T, url string, header ...string) *stream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, "GET", url+"/api/v2/changes", nil)
	require.NoError(t, err)
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, 200, resp.StatusCode)
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	s := &stream{t, make(chan string, 100), cancel}
	go func() {
		defer resp.Body.Close()
		defer close(s.ids)
		for lines := bufio.NewScanner(resp.Body); lines.Scan(); {
			if id, ok := strings.CutPrefix(lines.Text(), "id: "); ok {
				s.ids <- id
			}
		}
	}()
	return s
}

func (s *stream) next(why string) string {
	s.t.Helper()
	select {
	case id, ok := <-s.ids:
		require.True(s.t, ok, "the stream ended: %s", why)
		return id
	case <-time.After(5 * time.Second):
		require.Fail(s.t, "no message", why)
		return ""
	}
}

func (s *stream) quiet(why string) {
	s.t.Helper()
	select {
	case id := <-s.ids:
		assert.Fail(s.t, "unexpected message", "%s: %q", why, id)
	case <-time.After(150 * time.Millisecond):
	}
}

func post(t *testing.T, url string, body any) int {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	resp, err := http.Post(url, "application/json", bytes.NewReader(data))
	require.NoError(t, err)
	resp.Body.Close()
	return resp.StatusCode
}

func leaseEvent(id domain.WorkItemID, parent domain.EventID, lasts time.Duration) domain.Event {
	return domain.Event{
		ID: domain.NewEventID(), WorkItemID: id, Type: domain.EventWorkLeased, ActorID: "actor_1", Timestamp: time.Now(),
		ParentEventIDs: []domain.EventID{parent},
		Payload: domain.MustMarshalPayload(domain.LeasedPayload{
			LeaseID: "lease_1", LeaseDurationSec: int(lasts.Seconds()), LeaseExpiresAt: time.Now().Add(lasts), Generation: 1,
		}),
	}
}

func TestChangesAreAnnounced(t *testing.T) {
	srv, _ := setupServer(t)
	srv.SetSignatureMode(dsync.SignatureModeIgnore)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	s := listen(t, ts.URL)
	defer s.stop()
	s.next("at once, for what changed just before")
	s.quiet("nothing changed")

	created := domain.Event{
		ID: domain.NewEventID(), WorkItemID: "w1", Type: domain.EventWorkCreated, ActorID: "actor_1", Timestamp: time.Now(),
		Payload: domain.MustMarshalPayload(domain.WorkCreatedPayload{Title: "Item", Kind: "task"}),
	}
	sync := dsync.SyncRequest{ProjectKey: "TEST", NodeID: "node_1", Events: []domain.Event{created}}
	require.Equal(t, 200, post(t, ts.URL+"/api/v1/sync", sync))
	s.next("a new event")

	// Otherwise two that wait would keep waking each other.
	require.Equal(t, 200, post(t, ts.URL+"/api/v1/sync", sync))
	s.quiet("the same again")
	require.Equal(t, 200, post(t, ts.URL+"/api/v1/sync", dsync.SyncRequest{ProjectKey: "TEST", NodeID: "node_2"}))
	s.quiet("somebody only asked")

	bo, err := crypto.GenerateIdentity()
	require.NoError(t, err)
	name, err := bo.SignName("bo", time.Now())
	require.NoError(t, err)
	sync.Names = []domain.ActorName{name}
	require.Equal(t, 200, post(t, ts.URL+"/api/v1/sync", sync))
	s.next("a new name")
	require.Equal(t, 200, post(t, ts.URL+"/api/v1/sync", sync))
	s.quiet("the same name again")

	claim := dsync.ClaimRequest{ProjectKey: "TEST", NodeID: "node_1", Events: []domain.Event{leaseEvent("w1", "evt_unknown", time.Hour)}}
	require.Equal(t, 409, post(t, ts.URL+"/api/v1/claim", claim))
	s.quiet("a refused claim")
	claim.Events[0] = leaseEvent("w1", created.ID, 700*time.Millisecond)
	require.Equal(t, 200, post(t, ts.URL+"/api/v1/claim", claim))
	s.next("a granted claim")
	s.quiet("the lease still holds")
	last := s.next("the lease ran out")
	s.quiet("only once")

	// Who comes back is told only if they missed something.
	again := listen(t, ts.URL, "Last-Event-ID", last)
	again.quiet("nothing was missed")
	again.stop()
	again = listen(t, ts.URL, "Last-Event-ID", "other-1")
	again.next("the server was started anew since")
	again.stop()
}

// A lease that began before anybody listened, or before the server did.
func TestEarlierLeaseIsWatched(t *testing.T) {
	srv, db := setupServer(t)
	seedWorkItem(t, db, "w1", "Item", "task", "actor_1", time.Now())
	ctx := context.Background()
	heads, err := db.GetHeads(ctx, "w1")
	require.NoError(t, err)
	require.NoError(t, db.AppendEvents(ctx, []domain.Event{leaseEvent("w1", heads[0], 400*time.Millisecond)}))
	events, err := db.GetEventsForWorkItem(ctx, "w1")
	require.NoError(t, err)
	wi, err := domain.Reduce(domain.CausalOrder(events))
	require.NoError(t, err)
	require.NoError(t, db.UpsertWorkItem(ctx, wi))

	ts := httptest.NewServer(srv)
	defer ts.Close()
	s := listen(t, ts.URL)
	defer s.stop()
	s.next("at once")
	s.quiet("the lease still holds")
	s.next("the lease ran out")
	wi, err = db.GetWorkItem(ctx, "w1")
	require.NoError(t, err)
	assert.Nil(t, wi.LeaseHolder, "whoever looks now finds the item free")
}

func TestListeningOutlastsTimeLimitsButNotTheServer(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "db"))
	require.NoError(t, err)
	defer db.Close()
	meta := domain.DefaultMetaConfig("TEST")
	require.NoError(t, db.SaveMeta(context.Background(), &meta))
	blobs, err := blob.NewFSStore(t.TempDir())
	require.NoError(t, err)
	srv := server.New(db, blobs, slog.New(slog.DiscardHandler))
	srv.SetSignatureMode(dsync.SignatureModeIgnore)

	ts := httptest.NewUnstartedServer(nil)
	ts.Config = srv.HTTPServer("")
	ts.Config.ReadTimeout, ts.Config.WriteTimeout = 200*time.Millisecond, 200*time.Millisecond
	ts.Start()
	defer ts.Close()

	s := listen(t, ts.URL)
	s.next("at once")
	time.Sleep(500 * time.Millisecond)
	require.Equal(t, 200, post(t, ts.URL+"/api/v1/sync", dsync.SyncRequest{ProjectKey: "TEST", NodeID: "node_1", Events: []domain.Event{{
		ID: domain.NewEventID(), WorkItemID: "w1", Type: domain.EventWorkCreated, ActorID: "actor_1", Timestamp: time.Now(),
		Payload: domain.MustMarshalPayload(domain.WorkCreatedPayload{Title: "Item", Kind: "task"}),
	}}}))
	s.next("after the time limits")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	assert.NoError(t, ts.Config.Shutdown(ctx), "a listener must not hold up the end")
	_, open := <-s.ids
	assert.False(t, open)
}

func TestListeningNeedsAccess(t *testing.T) {
	srv, _ := setupServer(t)
	srv.SetAuthToken("s3cret")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v2/changes")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, 401, resp.StatusCode)

	s := listen(t, ts.URL, "Authorization", "Bearer s3cret")
	s.next("with the token")
	s.stop()

	r := httptest.NewRequest("POST", "/signin", strings.NewReader("token=s3cret"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	c := w.Result().Cookies()[0]
	s = listen(t, ts.URL, "Cookie", c.Name+"="+c.Value)
	s.next("in a signed-in browser")
	s.stop()
}
