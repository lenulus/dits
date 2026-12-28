package web_test

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/store/sqlite"
	"github.com/lenulus/dits/internal/web"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// project is a server's database that tests fill with events of any age.
type project struct {
	t    *testing.T
	db   *sqlite.Store
	last map[domain.WorkItemID]domain.EventID
}

func newProject(t *testing.T) *project {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "db"))
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	meta := domain.DefaultMetaConfig("SHOP")
	require.NoError(t, db.SaveMeta(context.Background(), &meta))
	return &project{t, db, map[domain.WorkItemID]domain.EventID{}}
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
	web.New(p.db, slog.New(slog.DiscardHandler)).Routes(r)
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
	for _, path := range []string{"/", "/items", "/items?q=" + "%3Cscript%3Ealert(1)%3C/script%3E"} {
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
