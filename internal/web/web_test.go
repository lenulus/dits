package web_test

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/lenulus/dits/internal/blob"
	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/store/sqlite"
	"github.com/lenulus/dits/internal/web"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// project is a server's database that tests fill with events of any age.
type project struct {
	t     *testing.T
	db    *sqlite.Store
	blobs blob.Store
	last  map[domain.WorkItemID]domain.EventID
}

func newProject(t *testing.T) *project {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "db"))
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	meta := domain.DefaultMetaConfig("SHOP")
	require.NoError(t, db.SaveMeta(context.Background(), &meta))
	blobs, err := blob.NewFSStore(t.TempDir())
	require.NoError(t, err)
	return &project{t, db, blobs, map[domain.WorkItemID]domain.EventID{}}
}

func (p *project) add(id, by string, ago time.Duration, kind domain.EventType, payload any) domain.EventID {
	p.t.Helper()
	ctx, wid := context.Background(), domain.WorkItemID(id)
	evt := domain.Event{
		ID: domain.NewEventID(), WorkItemID: wid, Type: kind, ActorID: domain.ActorID(by),
		Timestamp: time.Now().Add(-ago), Payload: domain.MustMarshalPayload(payload),
	}
	if last, ok := p.last[wid]; ok {
		evt.ParentEventIDs = []domain.EventID{last}
	}
	p.last[wid] = evt.ID
	require.NoError(p.t, p.db.AppendEvents(ctx, []domain.Event{evt}))
	events, err := p.db.GetEventsForWorkItem(ctx, wid)
	require.NoError(p.t, err)
	wi, err := domain.Reduce(domain.CausalOrder(events))
	require.NoError(p.t, err)
	if old, _ := p.db.GetWorkItem(ctx, wid); old != nil {
		wi.SharedID = old.SharedID
	}
	require.NoError(p.t, p.db.UpsertWorkItem(ctx, wi))
	if len(events) == 1 {
		_, err = p.db.AllocateSharedID(ctx, wid, "SHOP")
		require.NoError(p.t, err)
	}
	return evt.ID
}

func (p *project) create(id, title, body, priority string, ago time.Duration, dependsOn ...string) {
	p.t.Helper()
	p.add(id, "actor_ada", ago, domain.EventWorkCreated, domain.WorkCreatedPayload{Title: title, Body: body, Kind: "task"})
	if priority != "" {
		p.add(id, "actor_ada", ago, domain.EventWorkPrioritySet, domain.PrioritySetPayload{Priority: priority})
	}
	for _, on := range dependsOn {
		p.add(id, "actor_ada", ago, domain.EventWorkLinked, domain.RelationPayload{RelationType: "depends_on", TargetWorkItem: domain.WorkItemID(on)})
	}
}

// begin leases an item and starts an attempt. The lease lasts 30 minutes.
func (p *project) begin(id, by string, ago time.Duration) {
	p.t.Helper()
	p.add(id, by, ago, domain.EventWorkLeased, domain.LeasedPayload{
		LeaseID: domain.LeaseID("lease_" + id + by), LeaseDurationSec: 1800, LeaseExpiresAt: time.Now().Add(30*time.Minute - ago), Generation: 1,
	})
	p.add(id, by, ago, domain.EventWorkExecutionStarted, domain.ExecutionStartedPayload{AttemptID: domain.AttemptID("att_" + id + by)})
}

func (p *project) checkpoint(id, by string, ago time.Duration, text string, progress float64) {
	p.t.Helper()
	p.add(id, by, ago, domain.EventWorkCheckpointed, domain.CheckpointedPayload{AttemptID: domain.AttemptID("att_" + id + by), Summary: text, Progress: progress})
}

func (p *project) finish(id, by string, ago time.Duration, text string) {
	p.t.Helper()
	p.add(id, by, ago, domain.EventWorkExecutionCompleted, domain.ExecutionCompletedPayload{AttemptID: domain.AttemptID("att_" + id + by), Summary: text})
}

func (p *project) get(path string) *httptest.ResponseRecorder {
	p.t.Helper()
	r := chi.NewRouter()
	web.New(p.db, p.blobs, slog.New(slog.DiscardHandler)).Routes(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

// text is what a page says, without its markup.
func (p *project) text(path string) string {
	p.t.Helper()
	w := p.get(path)
	require.Equal(p.t, 200, w.Code, w.Body.String())
	body := regexp.MustCompile(`(?s)^.*<main`).ReplaceAllString(w.Body.String(), "<main")
	return strings.Join(strings.Fields(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(body, " ")), " ")
}

func (p *project) attach(id, by string, ago time.Duration, name, kind, content string) string {
	p.t.Helper()
	hash, err := blob.ComputeHash(strings.NewReader(content))
	require.NoError(p.t, err)
	require.NoError(p.t, p.blobs.Put(context.Background(), hash, strings.NewReader(content)))
	p.add(id, by, ago, domain.EventWorkArtifactAdded, domain.ArtifactAddedPayload{
		ArtifactID: domain.ArtifactID("art_" + name), ContentHash: hash, Filename: name, MimeType: kind, SizeBytes: int64(len(content)),
		ArtifactType: "report", SemanticRole: "final_output",
	})
	return hash
}

const hostile = `<script>alert(1)</script><img src=x onerror=alert(2)>`

// busyShop has an item in every state.
func busyShop(t *testing.T) *project {
	p := newProject(t)
	const day = 24 * time.Hour
	p.create("w1", "Set up the database", "Tables for products, customers and orders.", "high", 3*day)
	p.begin("w1", "actor_bo", 2*day)
	p.finish("w1", "actor_bo", 47*time.Hour, "Made 4 tables with migrations; all 12 tests pass.")
	p.add("w1", "actor_bo", 47*time.Hour, domain.EventWorkClosed, domain.ClosedPayload{})
	p.create("w2", "Take payments by card", "", "critical", 2*day, "w1")
	p.begin("w2", "actor_bo", 12*time.Minute)
	p.checkpoint("w2", "actor_bo", 9*time.Minute, "Found where the order total is worked out", 0.2)
	p.checkpoint("w2", "actor_bo", 3*time.Minute, "Payment form works; now handling refused cards", 0.6)
	p.create("w3", "Email a receipt", "Send it once the payment has gone through.", "", 2*day, "w2")
	p.create("w4", "Search products by name", "", "", 2*day)
	p.begin("w4", "actor_cy", 26*time.Minute)
	p.create("w5", "Import the old price list", "", "", 2*day)
	p.add("w5", "actor_cy", 5*time.Hour, domain.EventWorkBlocked, domain.BlockedPayload{Reason: "The price list file is protected with a password that nobody here has."})
	p.create("w6", "Show stock levels", "", "", 2*day)
	p.begin("w6", "actor_cy", 90*time.Minute)
	p.checkpoint("w6", "actor_cy", 80*time.Minute, "The query is written; the page is not", 0.5)
	p.create("w7", "Choose how to store pictures", "", "", 2*day)
	p.begin("w7", "actor_bo", 4*time.Hour)
	p.add("w7", "actor_bo", 230*time.Minute, domain.EventWorkObservationRecorded, domain.ObservationRecordedPayload{Summary: "The largest picture today is 9 MB."})
	timings := p.attach("w7", "actor_bo", 210*time.Minute, "timings.txt", "text/plain", "disk 4 ms\ndatabase 31 ms\n")
	p.add("w7", "actor_bo", 205*time.Minute, domain.EventWorkFindingRecorded, domain.FindingRecordedPayload{
		Statement: "Pictures load 8 times faster from disk than from the database.", Confidence: 0.9, EvidenceRefs: []string{timings},
		ProducedBy: &domain.ProducedBy{ActorID: "actor_bo", Tool: "benchmark"},
	})
	p.add("w7", "actor_bo", 200*time.Minute, domain.EventWorkDecisionRecorded, domain.DecisionRecordedPayload{
		Decision: "Keep pictures as files.", Rationale: "Faster, and backups stay small.", Alternatives: []string{"in the database", "with a hosting service"},
	})
	p.add("w7", "actor_ada", 190*time.Minute, domain.EventWorkCommented, domain.CommentPayload{Body: "Please think of backups too.\nThey run every night."})
	p.finish("w7", "actor_bo", 3*time.Hour, "Files on disk, named by their hash.")
	p.add("w7", "actor_bo", 3*time.Hour, domain.EventWorkReviewRequested, domain.ReviewRequestedPayload{ReviewID: "rev_1", Scope: "Is this fine for 50,000 pictures?"})
	p.create("w8", "Write the opening hours page", "", "", 26*time.Hour)
	p.create("w9", "Discount codes", "", "high", 25*time.Hour, "w4", "w8")
	p.create("w10", hostile, hostile, "", day)
	return p
}

func TestOverview(t *testing.T) {
	p := busyShop(t)
	text := p.text("/")

	assert.Contains(t, text, "3 need a person 2 in progress 3 ready 2 waiting 1 finished", "an interrupted item is ready too")
	needs, rest, _ := strings.Cut(text, "In progress")
	assert.Contains(t, needs, "Blocked · 5 h ago SHOP-5 Import the old price list The price list file is protected with a password that nobody here has. dits work unblock SHOP-5")
	assert.Contains(t, needs, "Review wanted · actor_bo · 3 h ago SHOP-7 Choose how to store pictures Is this fine for 50,000 pictures? dits work review-complete SHOP-7 --verdict approve dits work review-complete SHOP-7 --verdict request_changes --comment &#34;…&#34;")
	assert.NotContains(t, needs, "not closed", "SHOP-7 waits for its review")
	assert.Contains(t, needs, "Interrupted · actor_cy · 80 min ago SHOP-6")
	assert.Less(t, strings.Index(needs, "SHOP-5"), strings.Index(needs, "SHOP-6"), "the longest wait comes first")

	working, rest, _ := strings.Cut(rest, "Next")
	assert.Contains(t, working, "actor_bo SHOP-2 Take payments by card Payment form works; now handling refused cards 60% Last heard 3 min ago Started 12 min ago Lease ends in 17 min")
	assert.Contains(t, working, "actor_cy SHOP-4 Search products by name No word yet Started 26 min ago")
	next, rest, _ := strings.Cut(rest, "Waiting for other work")
	assert.Contains(t, next, "SHOP-8 Write the opening hours page ready; holds up 1 other")
	waiting, done, _ := strings.Cut(rest, "Finished lately")
	assert.Contains(t, waiting, "SHOP-9 Discount codes high waits for SHOP-4 , SHOP-8")
	assert.Contains(t, waiting, "SHOP-3 Email a receipt waits for SHOP-2")
	assert.Contains(t, done, "SHOP-1 Set up the database actor_bo · 47 h ago Made 4 tables")

	html := p.get("/").Body.String()
	assert.Equal(t, 1, strings.Count(html, `<li class="quiet">`), "only who has not been heard from for most of the lease")
}

func TestOverviewUsesNames(t *testing.T) {
	p := busyShop(t)
	require.NoError(t, p.db.SaveActorName(context.Background(), domain.ActorName{ActorID: "actor_bo", Name: "bo", NamedAt: time.Now(), Signature: []byte("x")}))
	assert.Contains(t, p.text("/"), "bo SHOP-2 Take payments")
}

func TestOverviewOfEmptyProject(t *testing.T) {
	assert.Contains(t, newProject(t).text("/"), "There is no work here yet")
}

func TestLongListsAreCut(t *testing.T) {
	p := newProject(t)
	for i := range 15 {
		p.create("w"+string(rune('a'+i)), "Item", "", "", time.Hour)
	}
	assert.Contains(t, p.text("/"), "3 more")
	assert.Equal(t, 15, strings.Count(p.text("/items"), "SHOP-"))
}

func TestItemsCanBeSearched(t *testing.T) {
	text := busyShop(t).text("/items?q=receipt")
	assert.Contains(t, text, "SHOP-3 Email a receipt")
	assert.Contains(t, text, "waits for SHOP-2", "though the search left that one out")
	assert.NotContains(t, text, "SHOP-4")
}

// What agents write is only ever text.
func TestTextIsEscaped(t *testing.T) {
	p := busyShop(t)
	p.add("w10", "actor_bo", 0, domain.EventWorkCommented, domain.CommentPayload{Body: hostile})
	p.add("w10", "actor_bo", 0, domain.EventWorkBlocked, domain.BlockedPayload{Reason: hostile})
	for _, path := range []string{"/", "/work/SHOP-10", "/items", "/items?q=" + "%3Cscript%3Ealert(1)%3C/script%3E"} {
		w := p.get(path)
		assert.Contains(t, w.Body.String(), "&lt;script&gt;alert(1)", path)
		assert.NotContains(t, w.Body.String(), "<script>alert", path)
		assert.NotContains(t, w.Body.String(), "<img", path)
		csp := w.Header().Get("Content-Security-Policy")
		assert.Contains(t, csp, "default-src 'none'")
		assert.NotContains(t, csp, "unsafe")
	}
}

func TestStaticFiles(t *testing.T) {
	p := newProject(t)
	for path, kind := range map[string]string{"/static/style.css": "text/css", "/static/live.js": "text/javascript", "/static/icon.svg": "image/svg+xml"} {
		w := p.get(path)
		assert.Equal(t, 200, w.Code, path)
		assert.Contains(t, w.Header().Get("Content-Type"), kind)
	}
}

func TestItemPage(t *testing.T) {
	p := busyShop(t)
	text := p.text("/work/SHOP-7")
	assert.Equal(t, text, p.text("/work/w7"), "by its internal ID")
	assert.Equal(t, text, p.text("/work/shop-7"), "whatever the case")

	assert.True(t, strings.HasPrefix(text, "SHOP-7 Choose how to store pictures completed, not closed Needs a person Review wanted"), text)
	assert.Contains(t, text, "Conclusions Pictures load 8 times faster from disk than from the database. 90% sure · shown by timings.txt")
	assert.Contains(t, text, "Files timings.txt report, final output · 25 bytes · actor_bo")
	_, history, _ := strings.Cut(text, "History")
	want := []string{
		"asked for a review 3 h ago Is this fine", "finished the work", "actor_ada commented 3 h ago Please think of backups too.",
		"decided 3 h ago Keep pictures as files. Because: Faster, and backups stay small. Instead of: in the database; with a hosting service",
		"concluded (90%) 3 h ago with benchmark", "attached timings.txt", "noticed", "started work", "leased this for 30 min", "actor_ada created this",
	}
	at := 0
	for _, w := range want {
		i := strings.Index(history[at:], w)
		require.GreaterOrEqual(t, i, 0, "%s, after %s", w, history[:at])
		at += i
	}

	text = p.text("/work/SHOP-2")
	assert.Contains(t, text, "In progress actor_bo Payment form works")
	assert.Contains(t, text, "Related items depends on SHOP-1 Set up the database (closed) depended on by SHOP-3 Email a receipt (open)")
}

func TestMissingItem(t *testing.T) {
	w := newProject(t).get("/work/SHOP-99")
	assert.Equal(t, 404, w.Code)
	assert.Contains(t, w.Body.String(), "There is no item SHOP-99 here")
	assert.Contains(t, w.Header().Get("Content-Type"), "text/html")
}

// A page or a picture with scripts must not run as one of the server's own.
func TestAttachedFiles(t *testing.T) {
	p := newProject(t)
	p.create("w1", "Item", "", "", time.Hour)
	for _, f := range []struct{ name, given, sent, how string }{
		{"a.html", "text/html", "text/plain; charset=utf-8", "inline"},
		{"a.svg", "image/svg+xml", "application/octet-stream", "attachment"},
		{"a.png", "image/png", "image/png", "inline"},
		{"a.json", "application/json", "text/plain; charset=utf-8", "inline"},
		{"a.bin", "", "application/octet-stream", "attachment"},
		{"a.pdf", "application/pdf", "application/octet-stream", "attachment"},
	} {
		p.attach("w1", "actor_bo", 0, f.name, f.given, hostile+f.name)
		w := p.get("/work/SHOP-1/files/art_" + f.name)
		assert.Equal(t, 200, w.Code, f.name)
		assert.Equal(t, hostile+f.name, w.Body.String())
		assert.Equal(t, f.sent, w.Header().Get("Content-Type"), f.name)
		assert.Equal(t, f.how+"; filename="+f.name, w.Header().Get("Content-Disposition"))
		assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
		assert.Contains(t, w.Header().Get("Content-Security-Policy"), "default-src 'none'")
	}
	assert.Equal(t, 404, p.get("/work/SHOP-1/files/art_other").Code)
}

// The history has words for every kind of event, and shows others as they are.
func TestEveryEventHasWords(t *testing.T) {
	src, err := os.ReadFile("../domain/event.go")
	require.NoError(t, err)
	kinds := regexp.MustCompile(`EventType = "([^"]+)"`).FindAllStringSubmatch(string(src), -1)
	require.Greater(t, len(kinds), 40)
	p := newProject(t)
	p.create("w1", "Item", "", "", time.Hour)
	for _, k := range kinds {
		if k[1] != "work.created" {
			evt := domain.Event{ID: domain.NewEventID(), WorkItemID: "w1", Type: domain.EventType(k[1]), ActorID: "actor_bo", Timestamp: time.Now(), Payload: []byte(`{"unread":"payload"}`)}
			require.NoError(t, p.db.AppendEvents(context.Background(), []domain.Event{evt}))
		}
	}
	assert.NotContains(t, p.text("/work/w1"), "unread")

	evt := domain.Event{ID: domain.NewEventID(), WorkItemID: "w1", Type: "work.sung_about", ActorID: "actor_bo", Timestamp: time.Now(), Payload: []byte(`{"song":"la"}`)}
	require.NoError(t, p.db.AppendEvents(context.Background(), []domain.Event{evt}))
	assert.Contains(t, p.text("/work/w1"), "sung about just now {&#34;song&#34;:&#34;la&#34;}")
}
