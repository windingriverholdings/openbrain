// Command openbrain provides CLI access to the OpenBrain knowledge base.
// Subcommands: capture, search, review, stats, import.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/windingriverholdings/openbrain/internal/brain"
	"github.com/windingriverholdings/openbrain/internal/config"
	"github.com/windingriverholdings/openbrain/internal/db"
	"github.com/windingriverholdings/openbrain/internal/embeddings"
	"github.com/windingriverholdings/openbrain/internal/intent"
	"github.com/windingriverholdings/openbrain/internal/version"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	// --version reports the build version and exits before any config load or
	// DB connection. This is the release canary's version-reporting path: it
	// must boot with zero dependencies so the smoke-test can assert the ldflags
	// stamp without a database or .env present.
	//
	// The trigger is the flag form ONLY. A bare "version" word would shadow the
	// free-text capture path (for example, "version 2 ships tomorrow" would be
	// swallowed instead of captured as a thought), so it is deliberately not a
	// trigger.
	//
	// The write error is checked (not discarded) and treated as a hard
	// failure: silently returning 0 on a failed print would make the
	// canary's version query indistinguishable from success to anything
	// that only checks the exit code.
	if os.Args[1] == "--version" {
		if _, err := fmt.Println(version.Version); err != nil {
			fmt.Fprintf(os.Stderr, "error: printing version failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	cfg := config.MustLoad()
	ctx := context.Background()

	pool, err := db.NewPool(ctx, cfg.DBUrl())
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: db connection failed: %v\n", err)
		os.Exit(1)
	}
	defer pool.Close()

	embedder := embeddings.NewOllamaEmbedder(cfg)

	// Validate embedding config for all subcommands except reembed
	// (reembed IS the fix for a mismatch).
	if os.Args[1] != "reembed" {
		configDB := db.NewPgxEmbeddingConfigDB(pool)
		if err := db.ValidateEmbeddingConfig(ctx, configDB, cfg.EmbeddingModel, cfg.EmbeddingDim); err != nil {
			slog.Error("embedding config validation failed", "error", err)
			os.Exit(1)
		}
		if err := db.ValidateEmbeddingStorage(ctx, pool, cfg.EmbeddingDim); err != nil {
			slog.Error("embedding storage validation failed", "error", err)
			os.Exit(1)
		}
	}

	b := brain.New(pool, embedder, cfg)

	switch os.Args[1] {
	case "capture":
		err = cmdCapture(ctx, b)
	case "search":
		err = cmdSearch(ctx, b)
	case "review":
		err = cmdReview(ctx, b)
	case "stats":
		err = cmdStats(ctx, b)
	case "reembed":
		err = cmdReembed(ctx, pool, embedder, cfg)
	case "import":
		err = fmt.Errorf("import not yet implemented — use MCP bulk_import tool")
	default:
		msg := strings.Join(os.Args[1:], " ")
		parsed := intent.Parse(msg)
		var result string
		result, err = b.Dispatch(ctx, parsed, "cli")
		if err == nil {
			fmt.Println(result)
		}
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func cmdCapture(ctx context.Context, b *brain.Brain) error {
	if len(os.Args) < 3 {
		return fmt.Errorf("usage: openbrain capture <text>")
	}
	text := strings.Join(os.Args[2:], " ")
	parsed := intent.ParsedIntent{
		Intent:      intent.Capture,
		Text:        text,
		ThoughtType: intent.InferType(text),
	}
	result, err := b.Dispatch(ctx, parsed, "cli")
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func cmdSearch(ctx context.Context, b *brain.Brain) error {
	if len(os.Args) < 3 {
		return fmt.Errorf("usage: openbrain search <query>")
	}
	query := strings.Join(os.Args[2:], " ")
	parsed := intent.ParsedIntent{Intent: intent.Search, Text: query, ThoughtType: "note"}
	result, err := b.Dispatch(ctx, parsed, "cli")
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func cmdReview(ctx context.Context, b *brain.Brain) error {
	parsed := intent.ParsedIntent{Intent: intent.Review, Text: "review", ThoughtType: "note"}
	result, err := b.Dispatch(ctx, parsed, "cli")
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func cmdStats(ctx context.Context, b *brain.Brain) error {
	parsed := intent.ParsedIntent{Intent: intent.Stats, Text: "stats", ThoughtType: "note"}
	result, err := b.Dispatch(ctx, parsed, "cli")
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

func cmdReembed(ctx context.Context, pool *pgxpool.Pool, embedder embeddings.Embedder, cfg *config.Config) error {
	all := len(os.Args) > 2 && os.Args[2] == "--all"
	reembedDB := db.NewReembedDB(pool)
	if all {
		reembedDB = db.NewReembedAllDB(pool)
		fmt.Println("Re-embedding every thought (--all)...")
	} else {
		fmt.Println("Re-embedding all thoughts with NULL embeddings...")
		fmt.Println("NOTE: After migration 008, search may return degraded results until re-embedding completes.")
	}
	progressFn := func(processed, total int) {
		fmt.Fprintf(os.Stderr, "\r  progress: %d/%d", processed, total)
	}

	result, err := db.ReembedAll(ctx, reembedDB, embedder, cfg.EmbeddingDim, progressFn)
	if err != nil {
		// Print partial results even on error (circuit breaker, context cancel).
		if result != nil {
			fmt.Fprintf(os.Stderr, "\n")
			fmt.Printf("Re-embed aborted: %d total, %d succeeded, %d failed\n",
				result.Total, result.Succeeded, result.Failed)
			for _, e := range result.Errors {
				fmt.Fprintf(os.Stderr, "  error: %s\n", e)
			}
		}
		return fmt.Errorf("reembed: %w", err)
	}

	fmt.Fprintf(os.Stderr, "\n")
	fmt.Printf("Re-embed complete: %d total, %d succeeded, %d failed\n",
		result.Total, result.Succeeded, result.Failed)
	for _, e := range result.Errors {
		fmt.Fprintf(os.Stderr, "  error: %s\n", e)
	}

	// Only update embedding config if zero failures — mixed state is unsafe.
	if result.Failed == 0 {
		configDB := db.NewPgxEmbeddingConfigDB(pool)
		if err := configDB.UpdateEmbeddingConfig(ctx, cfg.EmbeddingModel, cfg.EmbeddingDim); err != nil {
			return fmt.Errorf("reembed succeeded but failed to update embedding config: %w", err)
		}
		fmt.Printf("Embedding config updated: model=%s, dim=%d\n", cfg.EmbeddingModel, cfg.EmbeddingDim)
	} else {
		fmt.Fprintf(os.Stderr, "Embedding config NOT updated due to %d failures — fix errors and re-run 'openbrain reembed'\n", result.Failed)
	}

	// Exit non-zero if any thoughts failed.
	return db.CheckReembedResult(result)
}

func printUsage() {
	fmt.Println(`OpenBrain CLI — personal knowledge base

Usage:
  openbrain capture <text>     Capture a thought
  openbrain search <query>     Search for thoughts
  openbrain review             Weekly review
  openbrain stats              Show statistics
  openbrain reembed            Re-embed all thoughts with NULL embeddings
  openbrain reembed --all      Re-embed every thought, including ones already embedded
  openbrain import <file>      Import from JSON file
  openbrain <text>             Auto-classify and dispatch
  openbrain --version          Print the build version and exit`)
}
