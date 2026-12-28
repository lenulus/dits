// Package mcp wires the dits-mcp Model Context Protocol server.
//
// The server is a thin adapter over internal/workops: each MCP tool handler
// opens a WorkOps against the configured project, invokes the corresponding
// method, and returns a JSON-encoded tool result. No DITS business logic
// lives here — this package is I/O only.
package mcp

import (
	"log/slog"

	"github.com/lenulus/pf/internal/logging"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Config carries the runtime config for the MCP server.
type Config struct {
	// ProjectRoot is the directory containing (or inside) a .dits/ repo.
	// If empty, each handler will fall back to cwd-based discovery.
	ProjectRoot string

	// Logger receives structured operational logs (one INFO line per tool
	// call by default; DEBUG/TRACE for redacted/full request payloads).
	// Defaults to a no-op logger when nil.
	Logger *slog.Logger
}

func (c Config) logger() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return logging.Discard()
}

// NewServer constructs an MCPServer with all dits_* tools registered.
func NewServer(cfg Config) *server.MCPServer {
	s := server.NewMCPServer(
		"dits-mcp",
		"0.1.0",
		server.WithToolCapabilities(true),
		server.WithInstructions(instructions),
	)
	registerTools(s, cfg)
	return s
}

// Serve runs the server over stdio. Blocks until EOF or error.
func Serve(cfg Config) error {
	return server.ServeStdio(NewServer(cfg))
}

// --- helpers for tool construction ---

// newTool is mcp.NewTool for tools that destroy nothing: every change is an
// event that adds to an item's history. The library assumes the opposite.
func newTool(name string, opts ...mcp.ToolOption) mcp.Tool {
	return mcp.NewTool(name, append([]mcp.ToolOption{mcp.WithDestructiveHintAnnotation(false)}, opts...)...)
}

func readOnly() mcp.ToolOption {
	return mcp.WithReadOnlyHintAnnotation(true)
}
