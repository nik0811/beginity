// Command seed loads the Beginity live founderverse cluster with generated
// accounts, or wipes a roster batch. It writes published rows with COPY and
// skips GraphQL rate limits and the AI hold path.
//
//	go run ./cmd/seed --roster-only
//	go run ./cmd/seed --dry-run --count 50
//	go run ./cmd/seed --live
//	go run ./cmd/seed --wipe-batch 3
//	go run ./cmd/seed --founder-only
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/beginity/backend/internal/seed"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("seed failed", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	var (
		count       = flag.Int("count", seed.DefaultCount, "number of seed accounts")
		rngSeed     = flag.Uint64("seed", seed.DefaultRNGSeed, "deterministic generator seed")
		rosterPath  = flag.String("roster", "", "accounts.csv path (default beginity-backend/seed/accounts.csv)")
		manifest    = flag.String("manifest", "", "image pool manifest (default beginity-backend/seed/images/manifest.json)")
		dryRun      = flag.Bool("dry-run", false, "generate and validate without writing the database")
		rosterOnly  = flag.Bool("roster-only", false, "write accounts.csv and exit")
		live        = flag.Bool("live", false, "port-forward founderverse and read cluster secrets")
		wipeBatch   = flag.Int("wipe-batch", 0, "delete seed emails in this roster batch")
		founderOnly = flag.Bool("founder-only", false, "update the founder profile and posts only")
		kubeContext = flag.String("context", seed.LiveContext, "kubectl context")
		namespace   = flag.String("namespace", seed.LiveNamespace, "kubectl namespace")
		skipMedia   = flag.Bool("skip-media-check", false, "do not require media.assets rows (local schema without media)")
		resume      = flag.Bool("resume", false, "continue a partial seed load instead of refusing existing seed accounts")
	)
	flag.Parse()

	root, err := backendRoot()
	if err != nil {
		return err
	}
	if *rosterPath == "" {
		*rosterPath = filepath.Join(root, seed.RosterRelPath)
	}
	if *manifest == "" {
		*manifest = filepath.Join(root, seed.ManifestRelPath)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *wipeBatch > 0 {
		return wipe(ctx, logger, *live, *kubeContext, *namespace, *rosterPath, *wipeBatch)
	}

	if *founderOnly {
		return founderOnlyRun(ctx, logger, *live, *kubeContext, *namespace)
	}

	accounts, err := seed.GenerateAccounts(seed.Options{Count: *count, RNGSeed: *rngSeed})
	if err != nil {
		return err
	}
	if err := seed.WriteRoster(*rosterPath, accounts); err != nil {
		return err
	}
	logger.Info("wrote roster", "path", *rosterPath, "accounts", len(accounts))

	if *rosterOnly {
		return nil
	}

	if *dryRun {
		follows := seed.BuildFollows(accounts, *rngSeed)
		logger.Info("dry-run generation ok", "accounts", len(accounts), "follows", len(follows), "regions", regionCounts(accounts))
		if _, err := seed.LoadManifest(*manifest); err != nil {
			return err
		}
		return nil
	}

	pool, err := seed.LoadManifest(*manifest)
	if err != nil {
		return err
	}
	accounts, err = seed.GenerateAccounts(seed.Options{Count: *count, RNGSeed: *rngSeed, AssignIDs: true, Pool: pool})
	if err != nil {
		return err
	}

	creds, cleanup, err := seed.LoadCreds(ctx, *live, *kubeContext, *namespace)
	if err != nil {
		return err
	}
	defer cleanup()

	db, err := pgxpool.New(ctx, creds.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect database")
	}
	defer db.Close()

	var mediaDB *pgxpool.Pool
	if creds.MediaDatabaseURL != "" {
		mediaDB, err = pgxpool.New(ctx, creds.MediaDatabaseURL)
		if err != nil {
			return fmt.Errorf("connect media database")
		}
		defer mediaDB.Close()
	}

	n, err := seed.SeedAccountCount(ctx, db)
	if err != nil {
		return err
	}
	if n > 0 && !*resume {
		return fmt.Errorf("seed accounts already exist (%d); refusing to create a second set", n)
	}

	loader := &seed.Loader{DB: db, MediaDB: mediaDB, Log: logger, Pool: pool, RNGSeed: *rngSeed}
	if !*skipMedia {
		if err := loader.VerifyMedia(ctx); err != nil {
			return err
		}
	}

	founderID, err := seed.UpdateFounder(ctx, db)
	if err != nil {
		return err
	}
	logger.Info("updated founder profile")
	if n > 0 && *resume {
		logger.Info("resuming partial seed load", "existing", n)
		if err := loader.Resume(ctx, accounts, founderID); err != nil {
			return err
		}
	} else if err := loader.Load(ctx, accounts, founderID); err != nil {
		return err
	}
	logger.Info("seed load complete", "accounts", len(accounts))
	return nil
}

func founderOnlyRun(ctx context.Context, logger *slog.Logger, live bool, kubeContext, namespace string) error {
	creds, cleanup, err := seed.LoadCreds(ctx, live, kubeContext, namespace)
	if err != nil {
		return err
	}
	defer cleanup()
	db, err := pgxpool.New(ctx, creds.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect database")
	}
	defer db.Close()
	if _, err := seed.UpdateFounder(ctx, db); err != nil {
		return err
	}
	logger.Info("updated founder profile")
	return nil
}

func wipe(ctx context.Context, logger *slog.Logger, live bool, kubeContext, namespace, roster string, batch int) error {
	creds, cleanup, err := seed.LoadCreds(ctx, live, kubeContext, namespace)
	if err != nil {
		return err
	}
	defer cleanup()
	db, err := pgxpool.New(ctx, creds.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect database")
	}
	defer db.Close()
	n, err := seed.WipeBatch(ctx, db, roster, batch)
	if err != nil {
		return err
	}
	logger.Info("wiped seed batch", "batch", batch, "deleted", n)
	return nil
}

func regionCounts(accounts []seed.Account) map[string]int {
	out := map[string]int{}
	for _, a := range accounts {
		out[a.Region]++
	}
	return out
}

func backendRoot() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	candidates := []string{wd, filepath.Join(wd, "beginity-backend")}
	for _, c := range candidates {
		if _, err := os.Stat(filepath.Join(c, "go.mod")); err == nil {
			return c, nil
		}
	}
	return "", fmt.Errorf("run from the beginity-backend directory")
}
