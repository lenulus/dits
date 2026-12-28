package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

const (
	heartbeat    = 25 * time.Second // proxies often close what is silent for a minute
	sendPatience = 30 * time.Second
	maxListeners = 1000
)

// changes tells listeners that something changed, not what: they look for
// themselves. So a listener that misses a message, or gets one too many, is
// none the worse for it.
type changes struct {
	// nextExpiry returns when the next lease runs out, or zero.
	nextExpiry func(context.Context) (time.Time, error)
	logger     *slog.Logger

	mu        sync.Mutex
	epoch     string // differs each time the server starts
	count     uint64
	listeners map[chan struct{}]bool
	timer     *time.Timer
	closed    chan struct{}
	isClosed  bool
}

func newChanges(nextExpiry func(context.Context) (time.Time, error), logger *slog.Logger) *changes {
	b := make([]byte, 6)
	rand.Read(b)
	return &changes{
		nextExpiry: nextExpiry, logger: logger,
		epoch: hex.EncodeToString(b), listeners: map[chan struct{}]bool{}, closed: make(chan struct{}),
	}
}

// announce tells every listener that something changed.
func (c *changes) announce() {
	c.mu.Lock()
	c.count++
	for l := range c.listeners {
		select {
		case l <- struct{}{}:
		default: // it has yet to take the last one, and will look after that
		}
	}
	listening := len(c.listeners) > 0
	c.mu.Unlock()
	if listening {
		c.watchLeases()
	}
}

// watchLeases sets the timer for the next lease that runs out. That frees an
// item, but no event marks it, and nobody asks for anything at that moment.
func (c *changes) watchLeases() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	next, err := c.nextExpiry(ctx)
	if err != nil {
		c.logger.Warn("cannot tell when the next lease runs out", "error", err)
	}

	// A timer does not count the time that a computer sleeps, so look again soon.
	wait, expires := time.Minute, false
	if left := time.Until(next); !next.IsZero() && left < wait {
		wait, expires = max(left, 0)+20*time.Millisecond, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	if c.isClosed || len(c.listeners) == 0 {
		return
	}
	c.timer = time.AfterFunc(wait, func() {
		if expires {
			c.announce()
		} else {
			c.watchLeases()
		}
	})
}

// version names the present state of things.
func (c *changes) version() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fmt.Sprintf("%s-%d", c.epoch, c.count)
}

func (c *changes) listen() (l chan struct{}, stop func(), ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isClosed || len(c.listeners) >= maxListeners {
		return nil, nil, false
	}
	l = make(chan struct{}, 1)
	c.listeners[l] = true
	return l, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.listeners, l)
	}, true
}

// close ends all streams. They would hold up the server's shutdown.
func (c *changes) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isClosed {
		return
	}
	c.isClosed = true
	close(c.closed)
	if c.timer != nil {
		c.timer.Stop()
	}
}

// handleChanges sends a message each time that something may have changed, as
// server-sent events, for as long as the client listens. The first comes at
// once, unless the client was here before and has missed nothing: what changed
// just before it began to listen would escape it otherwise.
func (s *Server) handleChanges(w http.ResponseWriter, r *http.Request) {
	changed, stop, ok := s.changes.listen()
	if !ok {
		w.Header().Set("Retry-After", "30")
		s.jsonError(w, "too many are listening for changes, or the server is stopping", http.StatusServiceUnavailable)
		return
	}
	defer stop()
	s.changes.watchLeases()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // nginx would hold the messages back

	// The server's time limits are for answers that end.
	conn := http.NewResponseController(w)
	conn.SetReadDeadline(time.Time{})
	send := func(text string) bool {
		conn.SetWriteDeadline(time.Now().Add(sendPatience))
		_, err := w.Write([]byte(text))
		return err == nil && conn.Flush() == nil
	}
	message := func() bool { return send("id: " + s.changes.version() + "\ndata: {}\n\n") }

	first := message
	if r.Header.Get("Last-Event-ID") == s.changes.version() {
		first = func() bool { return send(": nothing new\n\n") }
	}
	if !send("retry: 2000\n\n") || !first() {
		return
	}
	beat := time.NewTicker(heartbeat)
	defer beat.Stop()
	for ok := true; ok; {
		select {
		case <-r.Context().Done():
			return
		case <-s.changes.closed:
			return
		case <-changed:
			ok = message()
		case <-beat.C:
			ok = send(": still here\n\n")
		}
	}
}
