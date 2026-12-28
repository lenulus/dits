package workops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/lenulus/dits/internal/blob"
	"github.com/lenulus/dits/internal/crypto"
	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/store"
	dsync "github.com/lenulus/dits/internal/sync"
)

const defaultServerNodeID = domain.NodeID("server")

// SyncResult summarizes the outcome of a Sync call.
type SyncResult struct {
	ServerURL    string `json:"server_url"`
	Pushed       int    `json:"pushed_events"`
	Pulled       int    `json:"pulled_events"`
	NewSharedIDs int    `json:"new_shared_ids"`
	// Renumbered lists local items whose provisional shared ID was replaced.
	// The old ID may now refer to a different work item.
	Renumbered []store.SharedIDChange `json:"renumbered,omitempty"`
	// Received lists the items that pulled events changed.
	Received        []domain.WorkItemID `json:"-"`
	BlobsUploaded   int                 `json:"blobs_uploaded"`
	BlobsDownloaded int                 `json:"blobs_downloaded"`
	// MetaRefused says why the server did not take the project settings here.
	MetaRefused string `json:"meta_refused,omitempty"`
	// Unverified counts pulled events whose author could not be confirmed.
	Unverified int `json:"unverified"`
}

// Sync runs one push/pull cycle against the configured (or supplied) remote.
// If serverURL is empty, the project's configured remote is used. If neither
// is set, an error is returned. The first explicit URL is persisted to config
// (matching the CLI behavior).
func (w *WorkOps) Sync(ctx context.Context, serverURL string) (*SyncResult, error) {
	return w.sync(ctx, serverURL, 0)
}

// sync is Sync, but gives up if the server takes longer than patience to answer
// (0: no limit). What it answered is then still applied in full, and files are
// still copied: a later sync would not do that again.
func (w *WorkOps) sync(ctx context.Context, serverURL string, patience time.Duration) (*SyncResult, error) {
	proj := w.Proj

	if serverURL == "" {
		serverURL = proj.Config.ServerURL
	}
	if serverURL == "" {
		return nil, fmt.Errorf("no server URL configured, so your work is only on this machine; if it should be shared, someone must run 'dits remote set <url>'")
	}
	if proj.Config.ServerURL == "" {
		proj.Config.ServerURL = serverURL
		if err := proj.SaveConfig(); err != nil {
			return nil, fmt.Errorf("saving config: %w", err)
		}
	}

	engine := dsync.NewEngineWithLogger(proj.DB, w.Logger())
	if w.AcceptForged {
		engine.AcceptForged()
	}
	// Others need the keys used here to verify what was done here.
	for _, id := range []*crypto.Identity{proj.Main, proj.Identity} {
		if id == nil {
			continue
		}
		if key, err := proj.DB.GetActorPublicKey(ctx, id.ActorID); err != nil {
			return nil, err
		} else if key == "" {
			if err := proj.DB.RegisterActor(ctx, id.ActorID, id.PublicKey, proj.Config.NodeID); err != nil {
				return nil, fmt.Errorf("storing a public key: %w", err)
			}
		}
	}
	newRequest := func() (*dsync.SyncRequest, error) {
		req, err := engine.BuildSyncRequest(ctx, proj.Config.NodeID, proj.Config.ProjectKey, defaultServerNodeID)
		if err != nil {
			return nil, fmt.Errorf("building sync request: %w", err)
		}
		if proj.Main != nil {
			req.ActorID = proj.Main.ActorID
			req.PublicKey = proj.Main.PublicKey
			if err := req.SignMeta(proj.Main); err != nil {
				return nil, fmt.Errorf("signing the project settings: %w", err)
			}
		}
		return req, nil
	}
	req, err := newRequest()
	if err != nil {
		return nil, err
	}

	token, err := proj.RemoteToken(serverURL)
	if err != nil {
		return nil, err
	}
	client := dsync.NewClient(serverURL).WithToken(token)
	askCtx, cancel := ctx, context.CancelFunc(func() {})
	if patience > 0 {
		askCtx, cancel = context.WithTimeout(ctx, patience)
	}
	resp, err := client.Sync(askCtx, req)
	if err == nil && resp.Forgotten {
		if err := engine.Restart(ctx, defaultServerNodeID, resp); err != nil {
			cancel()
			return nil, err
		}
		if req, err = newRequest(); err != nil {
			cancel()
			return nil, err
		}
		resp, err = client.Sync(askCtx, req)
	}
	cancel()
	if err != nil {
		return nil, fmt.Errorf("sync failed: %w", err)
	}
	applied, err := locked(w, ctx, func(ctx context.Context) (*dsync.Applied, error) {
		return engine.ApplySyncWithChanges(ctx, resp, defaultServerNodeID)
	})
	if errors.Is(err, dsync.ErrForged) {
		return nil, fmt.Errorf("nothing was taken from the server: %w. Someone may have changed the event or used that name. If you know why, take it anyway with: dits sync --accept-bad-signatures", err)
	}
	if err != nil {
		return nil, fmt.Errorf("applying sync response: %w", err)
	}

	result := &SyncResult{
		ServerURL: serverURL,
		Pushed:    len(req.Events),
		Pulled:    len(resp.Events),

		MetaRefused: resp.MetaRefused,
		Unverified:  applied.Unverified,
	}
	for _, e := range resp.Events {
		if e.WorkItemID != "" && !slices.Contains(result.Received, e.WorkItemID) {
			result.Received = append(result.Received, e.WorkItemID)
		}
	}
	for _, c := range applied.SharedIDs {
		if c.Old == "" {
			result.NewSharedIDs++
		} else {
			result.Renumbered = append(result.Renumbered, c)
		}
	}

	// Push blobs the server is missing.
	if pushed := collectArtifactHashes(req.Events); len(pushed) > 0 {
		missing, err := checkMissingBlobs(ctx, client, pushed)
		if err != nil {
			return result, fmt.Errorf("checking blobs: %w", err)
		}
		for _, h := range missing {
			rc, err := proj.Blobs.Get(ctx, h)
			if err != nil {
				continue
			}
			if err := uploadBlob(ctx, client, h, rc); err != nil {
				rc.Close()
				return result, fmt.Errorf("uploading blob %s: %w", h, err)
			}
			rc.Close()
			result.BlobsUploaded++
		}
	}

	// Pull blobs referenced by new events.
	if pulled := collectArtifactHashes(resp.Events); len(pulled) > 0 {
		for _, h := range pulled {
			has, _ := proj.Blobs.Has(ctx, h)
			if has {
				continue
			}
			if err := downloadBlob(ctx, client, h, proj.Blobs); err != nil {
				w.Logger().WarnContext(ctx, "blob download failed (continuing)",
					slog.String("hash", h),
					slog.Any("err", err),
				)
				continue
			}
			result.BlobsDownloaded++
		}
	}

	w.Logger().InfoContext(ctx, "sync completed",
		slog.String("server_url", serverURL),
		slog.Int("pushed", result.Pushed),
		slog.Int("pulled", result.Pulled),
		slog.Int("blobs_uploaded", result.BlobsUploaded),
		slog.Int("blobs_downloaded", result.BlobsDownloaded),
	)
	return result, nil
}

// collectArtifactHashes returns the files that events refer to, each once.
// Others may have sent the events, so a hash can be anything: those that no
// file can have are left out.
func collectArtifactHashes(events []domain.Event) []string {
	seen := make(map[string]bool)
	var hashes []string
	for _, e := range events {
		if e.Type != domain.EventWorkArtifactAdded && e.Type != domain.EventWorkEvidenceAttached {
			continue
		}
		var p struct { // both kinds have it
			ContentHash string `json:"content_hash"`
		}
		if json.Unmarshal(e.Payload, &p) == nil && blob.ValidHash(p.ContentHash) && !seen[p.ContentHash] {
			seen[p.ContentHash] = true
			hashes = append(hashes, p.ContentHash)
		}
	}
	return hashes
}

type blobCheckReq struct {
	Hashes []string `json:"hashes"`
}
type blobCheckResp struct {
	Present []string `json:"present"`
	Missing []string `json:"missing"`
}

func checkMissingBlobs(ctx context.Context, client *dsync.Client, hashes []string) ([]string, error) {
	data, _ := json.Marshal(blobCheckReq{Hashes: hashes})
	body, err := client.Do(ctx, http.MethodPost, "/api/v1/blobs/check", "application/json", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var result blobCheckResp
	if err := json.NewDecoder(body).Decode(&result); err != nil {
		return nil, err
	}
	return result.Missing, nil
}

func uploadBlob(ctx context.Context, client *dsync.Client, hash string, r io.Reader) error {
	body, err := client.Do(ctx, http.MethodPut, "/api/v1/blobs/"+hash, "application/octet-stream", r)
	if err != nil {
		return err
	}
	return body.Close()
}

func downloadBlob(ctx context.Context, client *dsync.Client, hash string, store interface {
	Put(context.Context, string, io.Reader) error
}) error {
	body, err := client.Do(ctx, http.MethodGet, "/api/v1/blobs/"+hash, "", nil)
	if err != nil {
		return err
	}
	defer body.Close()
	return store.Put(ctx, hash, body)
}
