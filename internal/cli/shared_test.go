package cli

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"context"
	"github.com/lenulus/dits/internal/blob"
	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/server"
	"github.com/lenulus/dits/internal/store/sqlite"
)

// newServer runs a server, which wrap can put something in front of.
func newServer(t *testing.T, wrap func(http.Handler) http.Handler) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	meta := domain.DefaultMetaConfig("ACME")
	if err := db.SaveMeta(context.Background(), &meta); err != nil {
		t.Fatal(err)
	}
	blobs, err := blob.NewFSStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(db, blobs, slog.New(slog.DiscardHandler))
	srv.SetSignatureMode("reject")
	var h http.Handler = srv
	if wrap != nil {
		h = wrap(srv)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts
}

func joined(t *testing.T, url string) cliProject {
	p := newProject(t)
	p.ok("remote", "set", url)
	p.ok("sync")
	return p
}

func TestServerGrantsLeases(t *testing.T) {
	ts := newServer(t, nil)
	a := joined(t, ts.URL)
	a.ok("work", "create", "T")
	a.ok("sync")
	machines := []cliProject{a}
	for range 5 {
		machines = append(machines, joined(t, ts.URL))
	}

	// All believe the item is free, and ask at the same time.
	type result struct {
		p   cliProject
		out string
		err error
	}
	results := make(chan result, len(machines))
	for _, p := range machines {
		go func() {
			out, errOut, err := p.run("work", "lease", "ACME-1")
			results <- result{p, out + errOut, err}
		}()
	}
	var winner cliProject
	losers := []cliProject{}
	for range machines {
		r := <-results
		if r.err == nil {
			winner = r.p
		} else {
			losers = append(losers, r.p)
			if !strings.Contains(r.out, "already leased by") {
				t.Errorf("a loser was told: %s", r.out)
			}
		}
	}
	if len(losers) != len(machines)-1 {
		t.Fatalf("%d of %d got the lease", len(machines)-len(losers), len(machines))
	}

	// Others see progress without the winner running sync, and can go on once it
	// is done.
	winner.ok("work", "start", "ACME-1")
	winner.ok("work", "checkpoint", "ACME-1", "Half way")
	b, c := losers[0], losers[1]
	b.ok("sync")
	if out := b.ok("work", "show", "ACME-1"); !strings.Contains(out, "Half way") {
		t.Errorf("the checkpoint did not arrive: %s", out)
	}
	winner.ok("work", "lease-release", "ACME-1")
	if out := c.ok("work", "lease", "ACME-1"); !strings.Contains(out, "You take over") {
		t.Errorf("taking over: %s", out)
	}
	c.ok("work", "start", "ACME-1")
	c.ok("work", "complete", "ACME-1", "Done")
	for _, p := range machines {
		p.ok("sync")
		if out := p.ok("work", "show", "ACME-1"); !strings.Contains(out, "closed") || strings.Contains(out, "Leased by") {
			t.Errorf("not the same everywhere: %s", out)
		}
	}
	// An agent's events are accepted although the machine presents its owner's key.
	b.ok("--as", "w1", "work", "comment", "ACME-1", "hello")
	b.ok("--as", "w1", "work", "create", "By an agent")
	b.ok("--as", "w1", "work", "lease", "ACME-2")
	// An agent of the same name elsewhere is someone else.
	b.ok("sync")
	c.ok("sync")
	if got := c.json("--as", "w1", "identity", "show")["name"]; got != "w1-2" {
		t.Errorf("agent with a taken name: %v", got)
	}
}

func TestLeaseWithoutServer(t *testing.T) {
	ts := newServer(t, nil)
	p := joined(t, ts.URL)
	p.ok("work", "create", "T")
	ts.Close()
	if out := p.fails("work", "lease", "ACME-1"); !strings.Contains(out, "--offline") {
		t.Errorf("lease: %s", out)
	}
	p.ok("work", "lease", "ACME-1", "--offline")
	// Work goes on, with a note that others cannot see it.
	if _, errOut, err := p.run("work", "start", "ACME-1"); err != nil || !strings.Contains(errOut, "do not see it yet") {
		t.Errorf("start: %v %s", err, errOut)
	}
}

func TestLeaseFromOldServer(t *testing.T) {
	ts := newServer(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/claim" {
				http.NotFound(w, r)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	p := joined(t, ts.URL)
	p.ok("work", "create", "T")
	if _, errOut, err := p.run("work", "lease", "ACME-1"); err != nil || !strings.Contains(errOut, "too old") {
		t.Errorf("lease: %v %s", err, errOut)
	}
}

// Agents choose from what these commands show, and poll them while they wait.
func TestShowingItemsSyncsFirst(t *testing.T) {
	ts := newServer(t, nil)
	a, b := joined(t, ts.URL), joined(t, ts.URL)
	for i, args := range [][]string{{"work", "ready"}, {"work", "list"}, {"work", "show", "ACME-3"}, {"work", "inbox"}} {
		title := "Title " + strings.Repeat("x", i+1) + "."
		a.ok("work", "create", title)
		id := "ACME-" + string(rune('1'+i))
		a.ok("sync")
		if args[1] == "inbox" {
			a.ok("work", "handoff", id, "--to", b.json("identity", "show")["actor_id"].(string), "--context", "Please")
			a.ok("sync")
		}
		if out, _, _ := b.run(append(args, "--offline")...); strings.Contains(out, title) {
			t.Errorf("%v --offline asked the server: %s", args, out)
		}
		if out := b.ok(args...); !strings.Contains(out, title) {
			t.Errorf("%v did not get the latest: %s", args, out)
		}
	}
	// What was done here goes out, too.
	b.ok("work", "comment", "ACME-1", "from b")
	b.ok("work", "ready")
	if out := a.ok("work", "show", "ACME-1"); !strings.Contains(out, "from b") {
		t.Errorf("the comment did not arrive: %s", out)
	}

	ts.Close()
	out, errOut, err := b.run("work", "list", "--json")
	if err != nil || !strings.Contains(errOut, "may be out of date (last synced ") || !strings.HasPrefix(out, "[") {
		t.Errorf("list without a server: %v %s %s", err, errOut, out)
	}
	if _, errOut, err := b.run("work", "list", "--offline"); err != nil || errOut != "" {
		t.Errorf("list --offline: %v %s", err, errOut)
	}
}

// Both machines made an ACME-1. The one that syncs last sees its own item
// under that ID until then, and must get that item, not the other's.
func TestShowKeepsToTheItemMeant(t *testing.T) {
	ts := newServer(t, nil)
	a, b := joined(t, ts.URL), joined(t, ts.URL)
	b.ok("work", "create", "Of b")
	a.ok("work", "create", "Of a")
	a.ok("sync")
	out, errOut, err := b.run("work", "show", "ACME-1")
	if err != nil || !strings.Contains(out, "Of b") || !strings.Contains(out, "ACME-2") || !strings.Contains(errOut, "ACME-1 is now ACME-2") {
		t.Errorf("show: %v %s %s", err, errOut, out)
	}
}

func TestShowingItemsDoesNotWaitForASlowServer(t *testing.T) {
	t.Parallel()
	stop := make(chan struct{})
	var slow atomic.Bool
	ts := newServer(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if slow.Load() {
				<-stop
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	p := joined(t, ts.URL)
	slow.Store(true)
	defer close(stop)
	start := time.Now()
	// Without the server, nobody knows whether there is new work: not 4.
	if out := p.exits(3, "work", "ready"); !strings.Contains(out, "out of date") {
		t.Errorf("ready: %s", out)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("waited %s", d)
	}
	p.exits(4, "work", "ready", "--offline")
}

func TestExitStatusWithoutTheServer(t *testing.T) {
	ts := newServer(t, nil)
	p := joined(t, ts.URL)
	p.exits(4, "work", "ready")
	p.exits(4, "work", "list")
	ts.Close()
	for _, cmd := range []string{"ready", "list"} {
		if out := p.exits(3, "work", cmd); !strings.Contains(out, "there may be some") || strings.Contains(out, "every item is finished") {
			t.Errorf("%s: %s", cmd, out)
		}
	}
	p.exits(1, "work", "lease", "--next")
	p.exits(1, "work", "lease", "--next", "--wait")
}

// Agents that ask at the same moment must all get work, and each their own.
func TestLeaseNextGivesEachAnother(t *testing.T) {
	const agents, items = 6, 4
	run := func(t *testing.T, ps []cliProject, args func(i int) []string) {
		type result struct {
			id, errOut string
			err        error
		}
		results := make(chan result, agents)
		for i := range agents {
			go func() {
				out, errOut, err := ps[i%len(ps)].run(args(i)...)
				var got struct{ ID string }
				if err == nil {
					err = json.Unmarshal([]byte(out), &got)
				}
				results <- result{got.ID, errOut, err}
			}()
		}
		got := map[string]int{}
		for range agents {
			r := <-results
			if r.err == nil {
				got[r.id]++
			} else if !strings.Contains(r.err.Error()+r.errOut, "nothing is free now: 4 leased, 0 waiting") {
				t.Errorf("refused: %v %s", r.err, r.errOut)
			}
		}
		if len(got) != items {
			t.Errorf("leased %v, want %d different items", got, items)
		}
		for id, n := range got {
			if n > 1 {
				t.Errorf("%s was leased %d times", id, n)
			}
		}
	}
	t.Run("machines", func(t *testing.T) {
		ts := newServer(t, nil)
		ps := []cliProject{joined(t, ts.URL)}
		for range items {
			ps[0].ok("work", "create", "T")
		}
		ps[0].ok("sync")
		for range agents - 1 {
			ps = append(ps, joined(t, ts.URL))
		}
		run(t, ps, func(int) []string { return []string{"work", "lease", "--next", "--json"} })
	})
	for _, server := range []bool{false, true} {
		t.Run(fmt.Sprintf("one folder, server %v", server), func(t *testing.T) {
			p := newProject(t)
			if server {
				p = joined(t, newServer(t, nil).URL)
			}
			for range items {
				p.ok("work", "create", "T")
			}
			run(t, []cliProject{p}, func(i int) []string {
				return []string{"--as", fmt.Sprintf("w%d", i), "work", "lease", "--next", "--json"}
			})
		})
	}
}

// One waits on another machine, while the server is away for a moment.
func TestLeaseNextWaitsForOtherMachines(t *testing.T) {
	t.Parallel()
	var away atomic.Bool
	ts := newServer(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if away.Load() {
				panic(http.ErrAbortHandler)
			}
			h.ServeHTTP(w, r)
		})
	})
	a := joined(t, ts.URL)
	a.ok("work", "create", "First")
	a.ok("work", "create", "Second", "--depends-on", "ACME-1")
	a.ok("sync")
	a.ok("work", "lease", "ACME-1")
	b := joined(t, ts.URL)
	done := make(chan string)
	go func() {
		out, errOut, _ := b.run("work", "lease", "--next", "--wait")
		done <- errOut + out
	}()
	time.Sleep(time.Second)
	away.Store(true)
	time.Sleep(3500 * time.Millisecond)
	away.Store(false)
	a.ok("work", "close", "ACME-1")
	select {
	case out := <-done:
		if !strings.Contains(out, "Leased ACME-2") {
			t.Errorf("waited: %s", out)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("it went on waiting")
	}

	away.Store(true)
	start := time.Now()
	if out := a.fails("work", "lease", "--next", "--wait"); !strings.Contains(out, "did not grant") || time.Since(start) > 10*time.Second {
		t.Errorf("without a server from the start: %s", out)
	}
}

func TestSyncSaysThatSettingsWereRefused(t *testing.T) {
	p := joined(t, newServer(t, nil).URL)
	p.ok("meta", "label", "add", "urgent")
	if out := p.ok("sync"); !strings.Contains(out, "Not sent: the project settings") || !strings.Contains(out, "--admin actor_") {
		t.Errorf("sync: %s", out)
	}
}

// Who waits is told when to look, and otherwise leaves the server alone.
func TestLeaseNextWaitsWithoutAsking(t *testing.T) {
	for what, told := range map[string]bool{"told of changes": true, "older server": false} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			var syncs atomic.Int32
			ts := newServer(t, func(h http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == "/api/v1/sync":
						syncs.Add(1)
					case r.URL.Path == "/api/v2/changes" && !told:
						http.NotFound(w, r)
						return
					}
					h.ServeHTTP(w, r)
				})
			})
			a := joined(t, ts.URL)
			a.ok("work", "create", "First")
			a.ok("work", "create", "Second", "--depends-on", "ACME-1")
			a.ok("sync")
			a.ok("work", "lease", "ACME-1")
			b := joined(t, ts.URL)
			done := make(chan string)
			go func() {
				out, errOut, _ := b.run("work", "lease", "--next", "--wait")
				done <- errOut + out
			}()
			time.Sleep(1500 * time.Millisecond)
			before := syncs.Load()
			time.Sleep(4 * time.Second)
			if n := syncs.Load() - before; told && n > 0 || !told && n == 0 {
				t.Errorf("synced %d times while nothing happened", n)
			}
			a.ok("work", "complete", "ACME-1", "x")
			closed := time.Now()
			select {
			case out := <-done:
				if !strings.Contains(out, "Leased ACME-2") {
					t.Errorf("waited: %s", out)
				}
				if d := time.Since(closed); told && d > 6*time.Second {
					t.Errorf("noticed only after %s", d)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("it went on waiting")
			}
		})
	}
}
