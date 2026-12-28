package workops_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/project"
	"github.com/lenulus/dits/internal/server"
	"github.com/lenulus/dits/internal/workops"
	"github.com/stretchr/testify/require"
)

// An agent whose lease ran out must not work on what someone else has by now.
func TestLateAgents(t *testing.T) {
	ctx := context.Background()
	quiet := slog.New(slog.DiscardHandler)
	const lease = 2 * time.Second // shorter, and it runs out during the setup

	type team struct {
		late, other *workops.WorkOps
		id          domain.WorkItemID
		notes       *[]string
		away        *atomic.Bool
		leasesLast  func(time.Duration)
	}
	setup := func(t *testing.T) team {
		open := func() *workops.WorkOps {
			proj, err := project.Init(t.TempDir(), "TEST")
			require.NoError(t, err)
			w := &workops.WorkOps{Proj: proj}
			w.SetLogger(quiet)
			t.Cleanup(func() { w.Shutdown() })
			return w
		}
		hub, away := open(), new(atomic.Bool)
		srv := server.New(hub.Proj.DB, hub.Proj.Blobs, quiet)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if away.Load() {
				panic(http.ErrAbortHandler)
			}
			srv.ServeHTTP(w, r)
		}))
		t.Cleanup(ts.Close)
		ts.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, 0)

		late, other := open(), open()
		// Only leases that are meant to run out are short, or a slow machine breaks the test.
		leasesLast := func(d time.Duration) {
			for _, w := range []*workops.WorkOps{hub, late, other} {
				meta, err := w.Proj.DB.GetCurrentMeta(ctx)
				require.NoError(t, err)
				meta.LeasePolicies = []domain.LeasePolicy{{WorkKindSlug: "task", DefaultDurationSec: int(d.Seconds())}}
				meta.Version++
				require.NoError(t, w.Proj.DB.SaveMeta(ctx, meta))
			}
		}
		leasesLast(lease)
		made, err := late.CreateWorkItem(ctx, "task", "A", "", nil)
		require.NoError(t, err)
		for _, w := range []*workops.WorkOps{late, other} {
			w.Proj.Config.ServerURL = ts.URL
			_, err = w.Sync(ctx, "")
			require.NoError(t, err)
		}
		notes := &[]string{}
		late.OnNotice = func(s string) { *notes = append(*notes, s) }
		_, err = late.Lease(ctx, made.WorkItem.ID, false)
		require.NoError(t, err)
		time.Sleep(lease + 100*time.Millisecond)
		leasesLast(time.Hour)
		return team{late, other, made.WorkItem.ID, notes, away, leasesLast}
	}
	ways := map[string]func(*workops.WorkOps, domain.WorkItemID) error{
		"checkpoint": func(w *workops.WorkOps, id domain.WorkItemID) error {
			_, err := w.Checkpoint(ctx, id, "late", 0)
			return err
		},
		"complete": func(w *workops.WorkOps, id domain.WorkItemID) error {
			_, err := w.Complete(ctx, id, "late", false)
			return err
		},
		"fail": func(w *workops.WorkOps, id domain.WorkItemID) error {
			_, err := w.Fail(ctx, id, "late", true)
			return err
		},
	}
	events := func(t *testing.T, w *workops.WorkOps, id domain.WorkItemID) int {
		evts, err := w.GetEvents(ctx, id)
		require.NoError(t, err)
		return len(evts)
	}

	for name, act := range ways {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			t.Run("taken over", func(t *testing.T) {
				t.Parallel()
				s := setup(t)
				_, err := s.other.Lease(ctx, s.id, false)
				require.NoError(t, err)
				err = act(s.late, s.id)
				require.ErrorContains(t, err, "you no longer hold TEST-1: "+string(s.other.ActorID())+" has taken it over. Nothing was recorded")
				require.ErrorContains(t, act(s.late, s.id), "has taken it over", "nor on a second try")

				done, err := s.other.Complete(ctx, s.id, "mine", false)
				require.NoError(t, err)
				require.Equal(t, domain.ClosedStatus, done.WorkItem.Status)
				before := events(t, s.other, s.id)
				require.ErrorContains(t, act(s.late, s.id), "took it over and has finished it")
				_, err = s.other.Sync(ctx, "")
				require.NoError(t, err)
				require.Equal(t, before, events(t, s.other, s.id), "nothing of the late agent's")
			})
			t.Run("taken over and left", func(t *testing.T) {
				t.Parallel()
				s := setup(t)
				s.leasesLast(lease)
				_, err := s.other.Lease(ctx, s.id, false)
				require.NoError(t, err)
				time.Sleep(lease + 100*time.Millisecond)
				require.ErrorContains(t, act(s.late, s.id), "was interrupted. To take it over, lease it first")
			})
			t.Run("still free", func(t *testing.T) {
				t.Parallel()
				s := setup(t)
				require.NoError(t, act(s.late, s.id))
				wi, err := s.late.Proj.DB.GetWorkItem(ctx, s.id)
				require.NoError(t, err)
				require.Len(t, wi.Attempts, 1, "the same attempt goes on")
				_, err = s.other.Sync(ctx, "")
				require.NoError(t, err)
				there, err := s.other.Proj.DB.GetWorkItem(ctx, s.id)
				require.NoError(t, err)
				require.Equal(t, wi.Attempts[0].Status, there.Attempts[0].Status)
				if name == "checkpoint" {
					require.NotNil(t, there.LeaseHolder)
					require.Contains(t, strings.Join(*s.notes, "\n"), "you have it again")
				}
			})
			t.Run("server away", func(t *testing.T) {
				t.Parallel()
				s := setup(t)
				s.away.Store(true)
				require.NoError(t, act(s.late, s.id))
				require.Contains(t, strings.Join(*s.notes, "\n"), "not known whether someone else has taken the item")
				wi, err := s.late.Proj.DB.GetWorkItem(ctx, s.id)
				require.NoError(t, err)
				require.Nil(t, wi.LeaseHolder)
			})
		})
	}
}

// Agents that share a folder, without a server.
func TestLateAgentWithoutServer(t *testing.T) {
	ctx := context.Background()
	w := newTestOps(t)
	meta, err := w.Proj.DB.GetCurrentMeta(ctx)
	require.NoError(t, err)
	meta.LeasePolicies = []domain.LeasePolicy{{WorkKindSlug: "task", DefaultDurationSec: 1}}
	meta.Version++
	require.NoError(t, w.Proj.DB.SaveMeta(ctx, meta))
	made, err := w.CreateWorkItem(ctx, "task", "A", "", nil)
	require.NoError(t, err)
	id, me := made.WorkItem.ID, w.Proj.Config.ActorID
	_, err = w.Lease(ctx, id, false)
	require.NoError(t, err)

	time.Sleep(1100 * time.Millisecond)
	wi, err := w.Checkpoint(ctx, id, "late, but nobody minds", 0)
	require.NoError(t, err)
	require.NotNil(t, wi.LeaseHolder)
	require.True(t, wi.LeaseExpiresAt.After(time.Now()))

	time.Sleep(1100 * time.Millisecond)
	w.Proj.Config.ActorID = "actor_other"
	_, err = w.Lease(ctx, id, false)
	require.NoError(t, err)
	w.Proj.Config.ActorID = me
	_, err = w.Complete(ctx, id, "late", false)
	require.ErrorContains(t, err, "actor_other has taken it over")
}
