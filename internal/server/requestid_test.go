package server

import (
	"bytes"
	"context"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/lenulus/dits/internal/logging"
	"github.com/lenulus/dits/internal/store/sqlite"
	dsync "github.com/lenulus/dits/internal/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerLogsTheClientsRequestID(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "s.db"))
	require.NoError(t, err)
	defer db.Close()
	var log bytes.Buffer
	srv := httptest.NewServer(New(db, nil, logging.New(&log, slog.LevelInfo, "json")))
	defer srv.Close()
	ctx := logging.WithRequestID(context.Background(), "req-of-the-client")
	_, _ = dsync.NewClient(srv.URL).Sync(ctx, &dsync.SyncRequest{NodeID: "n", ProjectKey: "TEST"})
	assert.Contains(t, log.String(), `"request_id":"req-of-the-client"`)
}
