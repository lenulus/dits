// Package mcp wires the dits-mcp Model Context Protocol server.
//
// The server is a thin adapter over internal/workops: each MCP tool handler
// opens a WorkOps against the configured project, invokes the corresponding
// method, and returns a JSON-encoded tool result. No DITS business logic
// lives here — this package is I/O only.
package mcp

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/lenulus/dits/internal/logging"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Config carries the runtime config for the MCP server.
type Config struct {
	// ProjectRoot is the directory containing (or inside) a .dits/ repo.
	// If empty, each handler will fall back to cwd-based discovery.
	ProjectRoot string

	// Agent is the agent to act as, where several share the project. If empty,
	// $DITS_AGENT or the git worktree decides, else the project's owner acts.
	Agent string

	// Model is what the agent runs on, kept with what it writes. If empty,
	// $DITS_MODEL is used.
	Model string

	// Logger receives structured operational logs (one INFO line per tool
	// call by default; DEBUG/TRACE for redacted/full request payloads).
	// Defaults to a no-op logger when nil.
	Logger *slog.Logger

	// gone is closed when the client has disconnected. Calls still finish then,
	// but there is no point in waiting for work.
	gone <-chan struct{}
}

func (c Config) logger() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return logging.Discard()
}

// NewServer constructs an MCPServer with all dits_* tools registered.
func NewServer(cfg Config) *server.MCPServer {
	var s *server.MCPServer
	s = server.NewMCPServer(
		"dits-mcp",
		"0.1.0",
		server.WithToolCapabilities(true),
		server.WithInstructions(instructions),
		server.WithToolHandlerMiddleware(func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
			return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if t := s.GetTool(req.Params.Name); t != nil {
					if err := checkArgs(t.Tool, req.GetArguments()); err != nil {
						return errResult(err)
					}
				}
				return next(ctx, req)
			}
		}),
	)
	registerTools(s, cfg)
	return s
}

// Serve runs the server over stdio. Blocks until EOF or error.
func Serve(cfg Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return serve(ctx, cfg, os.Stdin, os.Stdout)
}

func serve(ctx context.Context, cfg Config, in io.Reader, out io.Writer) error {
	gone := make(chan struct{})
	cfg.gone = gone
	s := server.NewStdioServer(NewServer(cfg))
	// Subagents share one server. Those that wait must not keep others from
	// working, as they would with the usual 5 calls at a time.
	server.WithWorkerPoolSize(50)(s)
	return s.Listen(ctx, &watchedReader{in: in, ended: sync.OnceFunc(func() { close(gone) })}, out)
}

// watchedReader tells when there is nothing more to read.
type watchedReader struct {
	in    io.Reader
	ended func()
}

func (r *watchedReader) Read(p []byte) (int, error) {
	n, err := r.in.Read(p)
	if err != nil {
		r.ended()
	}
	return n, err
}

// --- helpers for tool construction ---

// checkArgs refuses arguments a tool does not have. Ignoring them would lose
// what the agent meant to record while reporting success.
func checkArgs(tool mcp.Tool, args map[string]any) error {
	names := slices.Sorted(maps.Keys(tool.InputSchema.Properties))
	var wrong []string
	for _, name := range slices.Sorted(maps.Keys(args)) {
		if !slices.Contains(names, name) {
			wrong = append(wrong, "no argument "+name)
		}
	}
	for _, name := range tool.InputSchema.Required {
		if v, ok := args[name]; !ok || v == nil {
			wrong = append(wrong, name+" is required")
		}
	}
	if len(wrong) == 0 {
		return nil
	}
	has := "takes no arguments"
	if len(names) > 0 {
		has = "takes: " + strings.Join(names, ", ")
	}
	return fmt.Errorf("%s; nothing was done. %s %s", strings.Join(wrong, "; "), tool.Name, has)
}

// newTool is mcp.NewTool for tools that destroy nothing: every change is an
// event that adds to an item's history. The library assumes the opposite.
func newTool(name string, opts ...mcp.ToolOption) mcp.Tool {
	return mcp.NewTool(name, append([]mcp.ToolOption{mcp.WithDestructiveHintAnnotation(false)}, opts...)...)
}

func readOnly() mcp.ToolOption {
	return mcp.WithReadOnlyHintAnnotation(true)
}
