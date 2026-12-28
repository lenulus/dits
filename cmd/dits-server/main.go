package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/lenulus/dits/internal/blob"
	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/logging"
	"github.com/lenulus/dits/internal/server"
	"github.com/lenulus/dits/internal/store/sqlite"
	dsync "github.com/lenulus/dits/internal/sync"
)

// tokenEnv holds the access token when --token-file isn't used. There is no
// flag for the token itself because other users can see command lines.
const tokenEnv = "DITS_SERVER_TOKEN"

// loadToken returns the access token to require, or "" for none. Naming a token
// file that is missing or empty is an error, not an open server.
func loadToken(path string) (string, error) {
	if path == "" {
		return strings.TrimSpace(os.Getenv(tokenEnv)), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading token file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("token file %s is empty", path)
	}
	return token, nil
}

// onlyThisMachine reports whether only this machine can reach an address.
func onlyThisMachine(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8484", "listen address; the default serves only this machine, :8484 serves every network it is on")
	dbPath := flag.String("db", "dits-server.db", "database path")
	blobDir := flag.String("blobs", "./blobs", "blob storage directory")
	projectKey := flag.String("project", "", "project key (required)")
	signatureMode := flag.String("signature-mode", dsync.SignatureModeReject, "signature enforcement: warn, reject, or ignore")
	var admins []domain.ActorID
	flag.Func("admin", "actor ID that may change the project's settings with dits meta (see: dits identity show); repeat it for more (default: nobody)", func(id string) error {
		if !strings.HasPrefix(id, "actor_") {
			return errors.New("give an actor ID, such as actor_0123456789abcdef")
		}
		admins = append(admins, domain.ActorID(id))
		return nil
	})
	tokenFile := flag.String("token-file", "", "file holding an access token clients must present (default: $"+tokenEnv+"; neither: no token required)")
	logLevel := flag.String("log-level", "info", "log level: error, warn, info, debug, trace")
	logFormat := flag.String("log-format", "text", "log format: text or json")
	flag.Parse()

	if *projectKey == "" {
		fmt.Fprintln(os.Stderr, "error: --project is required")
		os.Exit(1)
	}

	switch *signatureMode {
	case dsync.SignatureModeWarn, dsync.SignatureModeReject, dsync.SignatureModeIgnore:
	default:
		fmt.Fprintf(os.Stderr, "error: unknown --signature-mode %q: use warn, reject or ignore\n", *signatureMode)
		os.Exit(2)
	}

	level, err := logging.Parse(*logLevel)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(2)
	}
	token, err := loadToken(*tokenFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(2)
	}
	logger := logging.New(os.Stdout, level, *logFormat)

	db, err := sqlite.Open(*dbPath)
	if err != nil {
		logger.Error("failed to open database", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	// Ensure meta config exists.
	meta, err := db.GetCurrentMeta(context.Background())
	if err != nil {
		logger.Error("failed to get meta", "error", err)
		os.Exit(1)
	}
	if meta == nil {
		m := domain.DefaultMetaConfig(*projectKey)
		if err := db.SaveMeta(context.Background(), &m); err != nil {
			logger.Error("failed to save meta", "error", err)
			os.Exit(1)
		}
		logger.Info("initialized meta config", "project", *projectKey)
	} else if meta.ProjectKey != *projectKey {
		logger.Error("this database is for another project", "database", *dbPath, "its_project", meta.ProjectKey, "project", *projectKey)
		os.Exit(1)
	}

	blobs, err := blob.NewFSStore(*blobDir)
	if err != nil {
		logger.Error("failed to create blob store", "error", err)
		os.Exit(1)
	}

	srv := server.New(db, blobs, logger)
	srv.SetSignatureMode(*signatureMode)
	srv.SetAuthToken(token)
	srv.SetAdmins(admins)
	httpSrv := srv.HTTPServer(*addr)
	if token == "" && !onlyThisMachine(*addr) {
		logger.Warn("anyone who can reach this address can use the server; require a token with --token-file", "addr", *addr)
	}

	// Graceful shutdown on SIGINT/SIGTERM.
	done := make(chan struct{})
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		sig := <-sigCh
		logger.Info("shutting down", "signal", sig)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(ctx); err != nil {
			logger.Error("shutdown error", "error", err)
		}
		close(done)
	}()

	logger.Info("dits-server starting", "addr", *addr, "project", *projectKey, "token_required", token != "")
	if err := httpSrv.ListenAndServe(); err != http.ErrServerClosed {
		logger.Error("server error", "error", err)
		os.Exit(1)
	}
	<-done
	logger.Info("server stopped")
}
