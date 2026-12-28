package workops

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync/atomic"
	"time"

	dsync "github.com/lenulus/dits/internal/sync"
)

// How often to look for work while waiting: often if nobody says when, seldom
// if the server does. Seldom but not never, should a message get lost, or an
// agent in the same directory change something that has not been sent.
const (
	nextPollEvery = 2 * time.Second
	nextPollCalm  = 30 * time.Second
)

// watcher tells one who waits when to look again.
type watcher struct {
	news chan struct{}
	live atomic.Bool // the server tells of changes
}

// watch listens to the project's server until ctx ends. If there is none, or it
// cannot tell of changes, the watcher goes by time alone.
func (w *WorkOps) watch(ctx context.Context, offline bool) *watcher {
	out := &watcher{news: make(chan struct{}, 1)}
	url := w.Proj.Config.ServerURL
	if offline || url == "" {
		return out
	}
	token, err := w.Proj.RemoteToken(url)
	if err != nil {
		return out // looking for work reports it
	}
	client := dsync.NewClient(url).WithToken(token)
	go func() {
		for {
			err := client.Listen(ctx, func() {
				// Only now is it sure that messages come through: a proxy may hold them.
				out.live.Store(true)
				select {
				case out.news <- struct{}{}:
				default:
				}
			})
			out.live.Store(false)
			if ctx.Err() != nil {
				return
			}
			w.Logger().Debug("not told of changes", "error", err)
			if errors.Is(err, dsync.ErrListenUnsupported) {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(nextPollEvery):
			}
		}
	}()
	return out
}

// pause waits until it is time to look again, but not beyond the deadline. soon
// says that the last look failed.
func (w *watcher) pause(ctx context.Context, deadline time.Time, soon bool) error {
	start := time.Now()
	// Not all at the same moment, where many wait.
	poll := nextPollEvery + rand.N(nextPollEvery/2)
	end := time.NewTimer(time.Until(deadline))
	defer end.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-end.C:
			return nil
		case <-w.news:
			if soon {
				continue // the server is in trouble: do not add to it
			}
			// Changes tend to come in twos and threes.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-end.C:
			case <-time.After(50*time.Millisecond + rand.N(250*time.Millisecond)):
			}
			return nil
		case <-tick.C:
			// The connection can come or go in the meantime.
			waited := time.Since(start)
			if waited >= nextPollCalm || waited >= poll && (soon || !w.live.Load()) {
				return nil
			}
		}
	}
}
