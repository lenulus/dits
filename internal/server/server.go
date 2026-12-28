package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/lenulus/pf/internal/blob"
	"github.com/lenulus/pf/internal/domain"
	"github.com/lenulus/pf/internal/logging"
	"github.com/lenulus/pf/internal/store"
	dsync "github.com/lenulus/pf/internal/sync"
)

type Server struct {
	db       store.DB
	blobs    blob.Store
	engine   *dsync.Engine
	router   chi.Router
	logger   *slog.Logger
	token    string     // required as a bearer token if set; see SetAuthToken
	syncLock sync.Mutex // serializes sync handlers; SQLite permits one writer
}

func New(db store.DB, blobs blob.Store, logger *slog.Logger) *Server {
	s := &Server{
		db:     db,
		blobs:  blobs,
		engine: dsync.NewEngineWithLogger(db, logger),
		logger: logger,
	}

	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(middleware.RequestID)
	r.Use(s.requireToken)

	// v1 protocol endpoints (sync, blobs)
	r.Post("/api/v1/sync", s.handleSync)
	r.Post("/api/v1/claim", s.handleClaim)
	r.Get("/api/v1/health", s.handleHealth)
	r.Post("/api/v1/blobs/check", s.handleBlobCheck)
	r.Put("/api/v1/blobs/{hash}", s.handleBlobUpload)
	r.Get("/api/v1/blobs/{hash}", s.handleBlobDownload)

	// v2 query API
	r.Route("/api/v2", func(r chi.Router) {
		r.Get("/work", s.handleListWorkItemsV2)
		r.Get("/work/{id}", s.handleGetWorkItemV2)
		r.Get("/work/{id}/events", s.handleWorkItemEvents)
		r.Get("/work/{id}/artifacts", s.handleWorkItemArtifacts)
		r.Get("/work/{id}/attempts", s.handleWorkItemAttempts)
		r.Get("/work/{id}/checkpoints", s.handleWorkItemCheckpoints)
		r.Get("/work/{id}/evals", s.handleWorkItemEvals)
		r.Get("/work/{id}/outcomes", s.handleWorkItemOutcomes)
		r.Get("/events", s.handleListEvents)
		r.Get("/meta", s.handleGetMeta)
	})

	s.router = r
	return s
}

// SetSignatureMode configures signature enforcement on the sync engine.
func (s *Server) SetSignatureMode(mode string) {
	s.engine.SetSignatureMode(mode)
}

// SetAdmins says whose changes to the project's settings to accept.
func (s *Server) SetAdmins(ids []domain.ActorID) { s.engine.SetAdmins(ids) }

// SetAuthToken makes every endpoint except health require "Authorization: Bearer
// <token>". An empty token leaves the server open. Call it before serving.
func (s *Server) SetAuthToken(token string) {
	s.token = token
}

func (s *Server) requireToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token != "" && r.URL.Path != "/api/v1/health" {
			scheme, given, _ := strings.Cut(r.Header.Get("Authorization"), " ")
			// Comparing hashes takes the same time whatever the token's length.
			got, want := sha256.Sum256([]byte(given)), sha256.Sum256([]byte(s.token))
			if !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				s.jsonError(w, "missing or invalid access token", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.router.ServeHTTP(w, r)
}

// HTTPServer returns a server for an address that drops clients which send or
// read too slowly. Its longest times are for files, on a slow connection.
func (s *Server) HTTPServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Minute,
		WriteTimeout:      10 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}

// The most that a JSON request can hold. A sync can carry a project's history.
const (
	maxSyncBytes  = 64 << 20
	maxOtherBytes = 4 << 20
)

// readJSON decodes a request's body. If it cannot, it answers and returns false.
func (s *Server) readJSON(w http.ResponseWriter, r *http.Request, most int64, v any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, most)).Decode(v)
	switch {
	case err == nil:
		return true
	case errors.As(err, new(*http.MaxBytesError)):
		s.jsonError(w, fmt.Sprintf("the request is larger than %d MiB", most>>20), http.StatusRequestEntityTooLarge)
	default:
		s.jsonError(w, fmt.Sprintf("invalid request: %v", err), http.StatusBadRequest)
	}
	return false
}

// --- Sync ---

func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	var req dsync.SyncRequest
	if !s.readJSON(w, r, maxSyncBytes, &req) {
		return
	}

	// Promote chi's RequestID into the logging-package context key so the
	// shared ContextHandler emits it as request_id on every record. Lets
	// a single ULID grep stitch worker MCP log + judge MCP log + this
	// server's log together for one round-trip.
	ctx := logging.WithRequestID(r.Context(), middleware.GetReqID(r.Context()))

	s.logger.InfoContext(ctx, "sync request",
		slog.String("node_id", string(req.NodeID)),
		slog.String("actor_id", string(req.ActorID)),
		slog.String("project", req.ProjectKey),
		slog.Int("events_pushed", len(req.Events)),
		slog.Int("heads", len(req.Heads)),
	)

	// Read endpoints (v2 query API, blob GETs) need no lock, because WAL keeps
	// reads non-blocking. The answer is sent without it: that can take a while.
	s.syncLock.Lock()
	resp, err := s.engine.HandleSync(ctx, req)
	s.syncLock.Unlock()
	if err != nil {
		s.logger.ErrorContext(ctx, "sync failed",
			slog.String("actor_id", string(req.ActorID)),
			slog.Any("err", err),
		)
		status := http.StatusInternalServerError
		if errors.Is(err, dsync.ErrWrongProject) {
			status = http.StatusForbidden
		}
		s.jsonError(w, fmt.Sprintf("sync failed: %v", err), status)
		return
	}

	s.logger.InfoContext(ctx, "sync response",
		slog.String("actor_id", string(req.ActorID)),
		slog.Int("events_pulled", len(resp.Events)),
		slog.Int("shared_ids", len(resp.SharedIDs)),
	)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// handleClaim answers 200 if the lease is granted, 409 if the client must sync
// first, and 403 if the item cannot be leased.
func (s *Server) handleClaim(w http.ResponseWriter, r *http.Request) {
	var req dsync.ClaimRequest
	if !s.readJSON(w, r, maxOtherBytes, &req) {
		return
	}
	ctx := logging.WithRequestID(r.Context(), middleware.GetReqID(r.Context()))
	s.syncLock.Lock()
	err := s.engine.HandleClaim(ctx, req)
	s.syncLock.Unlock()
	s.logger.InfoContext(ctx, "claim", slog.String("actor_id", string(req.ActorID)), slog.Any("refused", err))
	switch {
	case errors.Is(err, dsync.ErrClaimStale):
		s.jsonError(w, err.Error(), http.StatusConflict)
	case err != nil:
		s.jsonError(w, err.Error(), http.StatusForbidden)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("{}\n"))
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// --- Blob API ---

type blobCheckRequest struct {
	Hashes []string `json:"hashes"`
}

type blobCheckResponse struct {
	Present []string `json:"present"`
	Missing []string `json:"missing"`
}

func (s *Server) handleBlobCheck(w http.ResponseWriter, r *http.Request) {
	var req blobCheckRequest
	if !s.readJSON(w, r, maxOtherBytes, &req) {
		return
	}

	resp := blobCheckResponse{Present: []string{}, Missing: []string{}}
	for _, h := range req.Hashes {
		exists, err := s.blobs.Has(r.Context(), h)
		if errors.Is(err, blob.ErrInvalidHash) {
			s.jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err != nil {
			s.jsonError(w, "internal error", http.StatusInternalServerError)
			return
		}
		if exists {
			resp.Present = append(resp.Present, h)
		} else {
			resp.Missing = append(resp.Missing, h)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleBlobUpload(w http.ResponseWriter, r *http.Request) {
	hash := chi.URLParam(r, "hash")
	if hash == "" {
		s.jsonError(w, "missing hash", http.StatusBadRequest)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, blob.MaxBlobSize+1)
	if err := s.blobs.Put(r.Context(), hash, r.Body); err != nil {
		s.jsonError(w, fmt.Sprintf("upload failed: %v", err), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "hash": hash})
}

func (s *Server) handleBlobDownload(w http.ResponseWriter, r *http.Request) {
	hash := chi.URLParam(r, "hash")
	if hash == "" {
		s.jsonError(w, "missing hash", http.StatusBadRequest)
		return
	}

	rc, err := s.blobs.Get(r.Context(), hash)
	if errors.Is(err, blob.ErrInvalidHash) {
		s.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		s.jsonError(w, "blob not found", http.StatusNotFound)
		return
	}
	defer rc.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	io.Copy(w, rc)
}

// --- v2 Query API ---

func (s *Server) handleListWorkItemsV2(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := store.WorkItemFilter{}

	if v := q.Get("status"); v != "" {
		filter.Status = v
	}
	if v := q.Get("kind"); v != "" {
		filter.Kind = v
	}
	if v := q.Get("label"); v != "" {
		filter.Label = v
	}
	if v := q.Get("claimed_by"); v != "" {
		filter.ClaimedBy = domain.ActorID(v)
	}
	if v := q.Get("blocked"); v != "" {
		b := v == "true"
		filter.Blocked = &b
	}
	if v := q.Get("q"); v != "" {
		filter.Query = v
	}
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			filter.Limit = n
		}
	}
	if v := q.Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			filter.Offset = n
		}
	}

	// ready=true is the canonical "actionable now" filter. We deliberately
	// load the unfiltered set and apply domain.Queue in Go rather than
	// pushing the predicate into SQL. Two reasons:
	//
	//  1. Correctness. domain.IsReady also rejects items with a running
	//     authoritative attempt, which lives in the reduced Attempts slice
	//     and has no column on work_items, so SQL can't express it. Any
	//     SQL-only "ready" filter is a strict subset and will return items
	//     IsReady would reject.
	//
	//  2. Single source of truth. The dits_work_list MCP tool also routes
	//     through domain.Queue; both handlers are guarded by a
	//     conformance test (TestReadyFilterConformance) that checks they
	//     return the same set for the same state. Drift here is the kind
	//     of bug that's expensive to find without that test.
	//
	// If profiling ever shows this is hot — it isn't today; the dataset is
	// per-project and small — the optimization is to push status/lease
	// filters into SQL as a pre-filter and still apply IsReady in Go as a
	// post-filter. Do not replace the Go pass with SQL alone.
	readyFilter := q.Get("ready") == "true"

	limit, offset := filter.Limit, filter.Offset
	if readyFilter {
		filter.Limit, filter.Offset = 0, 0 // applied to the ready items below
	}
	items, err := s.db.ListWorkItems(r.Context(), filter)
	if err != nil {
		s.jsonError(w, fmt.Sprintf("listing work items: %v", err), http.StatusInternalServerError)
		return
	}

	if readyFilter {
		meta, err := s.db.GetCurrentMeta(r.Context())
		if err != nil {
			s.jsonError(w, "internal error", http.StatusInternalServerError)
			return
		}
		all, err := s.db.ListWorkItems(r.Context(), store.WorkItemFilter{})
		if err != nil {
			s.jsonError(w, fmt.Sprintf("listing work items: %v", err), http.StatusInternalServerError)
			return
		}
		items = domain.NewQueue(all, meta).Ready(items)
		items = items[min(max(offset, 0), len(items)):]
		if limit > 0 && limit < len(items) {
			items = items[:limit]
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"work_items": items, "count": len(items)})
}

func (s *Server) handleGetWorkItemV2(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	wi, err := s.db.GetWorkItemBySharedID(r.Context(), domain.SharedID(id))
	if err != nil {
		s.jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	if wi == nil {
		wi, err = s.db.GetWorkItem(r.Context(), domain.WorkItemID(id))
		if err != nil {
			s.jsonError(w, "internal error", http.StatusInternalServerError)
			return
		}
	}
	if wi == nil {
		s.jsonError(w, "work item not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(wi)
}

func (s *Server) handleWorkItemEvents(w http.ResponseWriter, r *http.Request) {
	wi := s.resolveWorkItem(w, r)
	if wi == nil {
		return
	}

	q := r.URL.Query()
	filter := store.EventFilter{
		WorkItemID: wi.ID,
		Limit:      100,
	}
	if v := q.Get("since"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			filter.Since = t
		}
	}
	if v := q.Get("type"); v != "" {
		filter.Type = domain.EventType(v)
	}

	events, err := s.db.ListEvents(r.Context(), filter)
	if err != nil {
		s.jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"events": events, "count": len(events)})
}

func (s *Server) handleWorkItemArtifacts(w http.ResponseWriter, r *http.Request) {
	wi := s.resolveWorkItem(w, r)
	if wi == nil {
		return
	}

	q := r.URL.Query()
	artType := q.Get("type")
	role := q.Get("role")

	artifacts := wi.Artifacts
	if artType != "" || role != "" {
		var filtered []domain.Artifact
		for _, a := range artifacts {
			if artType != "" && a.ArtifactType != artType {
				continue
			}
			if role != "" && a.SemanticRole != role {
				continue
			}
			filtered = append(filtered, a)
		}
		artifacts = filtered
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"artifacts": artifacts, "count": len(artifacts)})
}

func (s *Server) handleWorkItemAttempts(w http.ResponseWriter, r *http.Request) {
	wi := s.resolveWorkItem(w, r)
	if wi == nil {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"attempts": wi.Attempts, "count": len(wi.Attempts)})
}

func (s *Server) handleWorkItemCheckpoints(w http.ResponseWriter, r *http.Request) {
	wi := s.resolveWorkItem(w, r)
	if wi == nil {
		return
	}

	checkpoints := wi.Checkpoints
	if attemptID := r.URL.Query().Get("attempt_id"); attemptID != "" {
		var filtered []domain.Checkpoint
		for _, cp := range checkpoints {
			if string(cp.AttemptID) == attemptID {
				filtered = append(filtered, cp)
			}
		}
		checkpoints = filtered
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"checkpoints": checkpoints, "count": len(checkpoints)})
}

func (s *Server) handleWorkItemEvals(w http.ResponseWriter, r *http.Request) {
	wi := s.resolveWorkItem(w, r)
	if wi == nil {
		return
	}

	evals := wi.Evals
	q := r.URL.Query()
	if v := q.Get("subject_kind"); v != "" {
		var filtered []domain.Eval
		for _, ev := range evals {
			if ev.SubjectKind == v {
				filtered = append(filtered, ev)
			}
		}
		evals = filtered
	}
	if v := q.Get("verdict"); v != "" {
		var filtered []domain.Eval
		for _, ev := range evals {
			if ev.Verdict == v {
				filtered = append(filtered, ev)
			}
		}
		evals = filtered
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"evals": evals, "count": len(evals)})
}

func (s *Server) handleWorkItemOutcomes(w http.ResponseWriter, r *http.Request) {
	wi := s.resolveWorkItem(w, r)
	if wi == nil {
		return
	}

	outcomes := wi.Outcomes
	if v := r.URL.Query().Get("decision"); v != "" {
		var filtered []domain.Outcome
		for _, oc := range outcomes {
			if oc.Decision == v {
				filtered = append(filtered, oc)
			}
		}
		outcomes = filtered
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"outcomes": outcomes, "count": len(outcomes)})
}

func (s *Server) handleListEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := store.EventFilter{Limit: 100}

	if v := q.Get("since"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			filter.Since = t
		}
	}
	if v := q.Get("type"); v != "" {
		filter.Type = domain.EventType(v)
	}
	if v := q.Get("actor_id"); v != "" {
		filter.ActorID = domain.ActorID(v)
	}
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			filter.Limit = n
		}
	}

	events, err := s.db.ListEvents(r.Context(), filter)
	if err != nil {
		s.jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"events": events, "count": len(events)})
}

func (s *Server) handleGetMeta(w http.ResponseWriter, r *http.Request) {
	meta, err := s.db.GetCurrentMeta(r.Context())
	if err != nil {
		s.jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	if meta == nil {
		s.jsonError(w, "no meta configuration", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(meta)
}

// --- Helpers ---

func (s *Server) resolveWorkItem(w http.ResponseWriter, r *http.Request) *domain.WorkItem {
	id := chi.URLParam(r, "id")

	wi, err := s.db.GetWorkItemBySharedID(r.Context(), domain.SharedID(id))
	if err != nil {
		s.jsonError(w, "internal error", http.StatusInternalServerError)
		return nil
	}
	if wi == nil {
		wi, err = s.db.GetWorkItem(r.Context(), domain.WorkItemID(id))
		if err != nil {
			s.jsonError(w, "internal error", http.StatusInternalServerError)
			return nil
		}
	}
	if wi == nil {
		s.jsonError(w, "work item not found", http.StatusNotFound)
		return nil
	}
	return wi
}

func (s *Server) jsonError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
