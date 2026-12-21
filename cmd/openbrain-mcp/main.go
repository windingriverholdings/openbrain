// Command openbrain-mcp runs the OpenBrain MCP server over stdio,
// exposing tools for Claude Code integration.
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/windingriverholdings/openbrain/internal/brain"
	"github.com/windingriverholdings/openbrain/internal/config"
	"github.com/windingriverholdings/openbrain/internal/db"
	"github.com/windingriverholdings/openbrain/internal/embeddings"
	"github.com/windingriverholdings/openbrain/internal/version"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	// --version reports the build version and exits before any config load,
	// DB connection, or server start. A version check must boot with zero
	// dependencies: without this guard, running "openbrain-mcp --version"
	// silently ignored the flag, loaded config, connected to the live
	// database, and started a long-running MCP server, leaving an orphaned
	// process behind. version.HandleFlag is the single shared
	// implementation every openbrain binary delegates to. A non-nil err
	// (the write to stdout failed) must exit non-zero: silently returning 0
	// would make a failed version print indistinguishable from a
	// successful one to a caller that only checks the exit code.
	if handled, err := version.HandleFlag(os.Args[1:], os.Stdout); handled {
		if err != nil {
			slog.Error("printing version failed", "error", err)
			os.Exit(1)
		}
		return
	}

	cfg := config.MustLoad()
	ctx := context.Background()

	pool, err := db.NewPool(ctx, cfg.DBUrl())
	if err != nil {
		slog.Error("db connection failed", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	embedder := embeddings.NewOllamaEmbedder(cfg)

	// Validate embedding config matches DB before serving.
	configDB := db.NewPgxEmbeddingConfigDB(pool)
	if err := db.ValidateEmbeddingConfig(ctx, configDB, cfg.EmbeddingModel, cfg.EmbeddingDim); err != nil {
		slog.Error("embedding config validation failed", "error", err)
		os.Exit(1)
	}
	if err := db.ValidateEmbeddingStorage(ctx, pool, cfg.EmbeddingDim); err != nil {
		slog.Error("embedding storage validation failed", "error", err)
		os.Exit(1)
	}

	b := brain.New(pool, embedder, cfg)

	if err := serveMCP(ctx, cfg, b, embedder); err != nil {
		slog.Error("mcp server failed", "error", err)
		os.Exit(1)
	}
}
