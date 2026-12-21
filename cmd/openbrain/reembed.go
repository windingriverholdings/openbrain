package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/windingriverholdings/openbrain/internal/config"
	"github.com/windingriverholdings/openbrain/internal/db"
	"github.com/windingriverholdings/openbrain/internal/embeddings"
)

// reembedOpts are the parsed flags of `openbrain reembed`.
type reembedOpts struct {
	all bool // re-embed every thought, not just those with no embedding
	yes bool // skip the --all confirmation prompt
}

// parseReembedArgs accepts only --all and --yes. Anything else is an error:
// a typo such as -all must not silently fall back to the NULL-only mode.
func parseReembedArgs(args []string) (reembedOpts, error) {
	var o reembedOpts
	for _, a := range args {
		switch a {
		case "--all":
			o.all = true
		case "--yes":
			o.yes = true
		default:
			return o, fmt.Errorf("reembed: unknown argument %q (usage: openbrain reembed [--all [--yes]])", a)
		}
	}
	if o.yes && !o.all {
		return o, fmt.Errorf("reembed: --yes only applies to --all")
	}
	return o, nil
}

// checkReembedScope refuses a NULL-only re-embed after the configured model
// changed. That run would embed only the empty rows with the new model, then
// record the new model in embedding_config while every older vector still
// came from the old one, and search would compare vectors from two models.
func checkReembedScope(all bool, dbModel string, dbDim int, cfgModel string, cfgDim int) error {
	if all || (dbModel == cfgModel && dbDim == cfgDim) {
		return nil
	}
	return fmt.Errorf(
		"reembed: the embedding model changed from %s/%d to %s/%d, so existing vectors are stale; "+
			"run 'openbrain reembed --all' to rebuild every embedding", dbModel, dbDim, cfgModel, cfgDim)
}

// confirmReembedAll asks before overwriting every stored embedding. Anything
// but an explicit y/yes, including EOF from a non-interactive stdin, is no.
func confirmReembedAll(in io.Reader, out io.Writer) bool {
	fmt.Fprint(out, "Re-embed every thought? This overwrites all stored embeddings. [y/N]: ")
	line, _ := bufio.NewReader(in).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

func cmdReembed(ctx context.Context, pool *pgxpool.Pool, embedder embeddings.Embedder,
	cfg *config.Config, args []string, in io.Reader, out io.Writer) error {
	opts, err := parseReembedArgs(args)
	if err != nil {
		return err
	}

	configDB := db.NewPgxEmbeddingConfigDB(pool)
	dbModel, dbDim, err := configDB.GetEmbeddingConfig(ctx)
	if err != nil {
		return fmt.Errorf("reembed: %w", err)
	}
	if err := checkReembedScope(opts.all, dbModel, dbDim, cfg.EmbeddingModel, cfg.EmbeddingDim); err != nil {
		return err
	}
	// Fail before calling Ollama if the table cannot hold the new vectors;
	// otherwise every UPDATE fails and the run looks like an Ollama outage.
	if err := db.ValidateEmbeddingStorage(ctx, pool, cfg.EmbeddingDim); err != nil {
		return fmt.Errorf("reembed: %w", err)
	}

	reembedDB := db.NewReembedDB(pool)
	if opts.all {
		if !opts.yes && !confirmReembedAll(in, out) {
			return fmt.Errorf("reembed --all: not confirmed (pass --yes to run without a prompt)")
		}
		reembedDB = db.NewReembedAllDB(pool)
		fmt.Fprintln(out, "Re-embedding every thought (--all)...")
	} else {
		fmt.Fprintln(out, "Re-embedding all thoughts with NULL embeddings...")
	}
	progressFn := func(processed, total int) {
		fmt.Fprintf(os.Stderr, "\r  progress: %d/%d", processed, total)
	}

	result, err := db.ReembedAll(ctx, reembedDB, embedder, cfg.EmbeddingDim, progressFn)
	if err != nil {
		// Print partial results even on error (circuit breaker, context cancel).
		if result != nil {
			fmt.Fprintf(os.Stderr, "\n")
			fmt.Fprintf(out, "Re-embed aborted: %d total, %d succeeded, %d failed\n",
				result.Total, result.Succeeded, result.Failed)
			for _, e := range result.Errors {
				fmt.Fprintf(os.Stderr, "  error: %s\n", e)
			}
		}
		return fmt.Errorf("reembed: %w", err)
	}

	fmt.Fprintf(os.Stderr, "\n")
	fmt.Fprintf(out, "Re-embed complete: %d total, %d succeeded, %d failed\n",
		result.Total, result.Succeeded, result.Failed)
	for _, e := range result.Errors {
		fmt.Fprintf(os.Stderr, "  error: %s\n", e)
	}

	// Only update embedding config if zero failures — mixed state is unsafe.
	if result.Failed == 0 {
		if err := configDB.UpdateEmbeddingConfig(ctx, cfg.EmbeddingModel, cfg.EmbeddingDim); err != nil {
			return fmt.Errorf("reembed succeeded but failed to update embedding config: %w", err)
		}
		fmt.Fprintf(out, "Embedding config updated: model=%s, dim=%d\n", cfg.EmbeddingModel, cfg.EmbeddingDim)
	} else {
		fmt.Fprintf(os.Stderr, "Embedding config NOT updated due to %d failures — fix errors and re-run 'openbrain reembed'\n", result.Failed)
	}

	// Exit non-zero if any thoughts failed.
	return db.CheckReembedResult(result)
}
