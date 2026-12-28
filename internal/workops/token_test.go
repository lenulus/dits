package workops_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lenulus/dits/internal/blob"
	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/logging"
	"github.com/lenulus/dits/internal/project"
	"github.com/lenulus/dits/internal/server"
	"github.com/lenulus/dits/internal/store/sqlite"
	"github.com/lenulus/dits/internal/workops"
)

// startServer runs a server requiring token and returns its URL.
func startServer(t *testing.T, token string) string {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	meta := domain.DefaultMetaConfig("WTEST")
	if err := db.SaveMeta(context.Background(), &meta); err != nil {
		t.Fatal(err)
	}
	blobs, err := blob.NewFSStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(db, blobs, logging.Discard())
	srv.SetAuthToken(token)
	ts := httptest.NewServer(srv)
	t.Cleanup(func() { ts.Close(); db.Close() })
	return ts.URL
}

func TestServerToken(t *testing.T) {
	url := startServer(t, "s3cret")
	for _, tc := range []struct {
		path, auth string
		want       int
	}{
		{"/api/v1/health", "", 200},
		{"/api/v2/work", "", 401},
		{"/api/v2/work", "Bearer wrong", 401},
		{"/api/v2/work", "Bearer ", 401},
		{"/api/v2/work", "Basic s3cret", 401},
		{"/api/v2/work", "Bearer s3cret", 200},
		{"/api/v2/work", "bearer s3cret", 200},
		{"/api/v1/blobs/sha256:00", "", 401},
		{"/api/v1/sync", "", 401},
		{"/api/v1/health/../sync", "", 401},
	} {
		req, _ := http.NewRequest("GET", url+tc.path, nil)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("GET %s with %q: %d, want %d", tc.path, tc.auth, resp.StatusCode, tc.want)
		}
	}
}

func TestSyncWithToken(t *testing.T) {
	ctx := context.Background()
	t.Setenv(project.TokenEnv, "")
	url := startServer(t, "s3cret")

	a, b := newTestOps(t), newTestOps(t)
	item, err := a.CreateWorkItem(ctx, "task", "x", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(file, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Attach(ctx, item.WorkItem.ID, file, workops.AttachOptions{}); err != nil {
		t.Fatal(err)
	}

	if _, err := a.Sync(ctx, url); err == nil || !strings.Contains(err.Error(), "requires an access token") {
		t.Fatalf("sync without a token: %v", err)
	}
	if err := a.Proj.SaveRemoteToken(url, "wrong"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Sync(ctx, url); err == nil || !strings.Contains(err.Error(), "rejected the access token") {
		t.Fatalf("sync with a wrong token: %v", err)
	}

	// The stored token covers events and blobs, in both directions.
	if err := a.Proj.SaveRemoteToken(url, "s3cret"); err != nil {
		t.Fatal(err)
	}
	if res, err := a.Sync(ctx, url); err != nil || res.BlobsUploaded != 1 {
		t.Fatalf("sync: %+v, %v", res, err)
	}
	t.Setenv(project.TokenEnv, "s3cret")
	if res, err := b.Sync(ctx, url); err != nil || res.BlobsDownloaded != 1 {
		t.Fatalf("sync with the environment's token: %+v, %v", res, err)
	}
	t.Setenv(project.TokenEnv, "")

	// It is private, and only for the server it was saved for.
	info, err := os.Stat(filepath.Join(a.Proj.Root, project.DitsDir, "remote-token.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("token file mode %v", info.Mode())
	}
	if tok, err := a.Proj.RemoteToken("http://elsewhere.example"); err != nil || tok != "" {
		t.Errorf("token offered to another server: %q, %v", tok, err)
	}
}
