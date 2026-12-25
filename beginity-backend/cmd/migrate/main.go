package main

import (
	"errors"
	"log/slog"
	"os"

	"github.com/beginity/backend/internal/config"
	"github.com/beginity/backend/migrations"
	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	_ "github.com/golang-migrate/migrate/v4/source/iofs"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if len(os.Args) != 2 || (os.Args[1] != "up" && os.Args[1] != "down") {
		logger.Error("usage: migrate <up|down>")
		os.Exit(2)
	}

	environment := os.Getenv("APP_ENV")
	if environment == "" {
		logger.Error("APP_ENV must be explicitly set")
		os.Exit(1)
	}
	if environment != "development" && environment != "test" && environment != "production" {
		logger.Error("APP_ENV must be development, test, or production")
		os.Exit(1)
	}
	databaseURL := os.Getenv("MIGRATION_DATABASE_URL")
	if databaseURL == "" {
		logger.Error("MIGRATION_DATABASE_URL is required")
		os.Exit(1)
	}
	if err := config.ValidateDatabaseURL(databaseURL, environment); err != nil {
		logger.Error("invalid migration database configuration", "error", err)
		os.Exit(1)
	}
	if environment == "production" && os.Args[1] == "down" {
		logger.Error("down migrations are disabled in production; use a reviewed forward migration")
		os.Exit(2)
	}

	source, err := iofs.New(migrations.Files, ".")
	if err != nil {
		logger.Error("could not open embedded migrations", "error", err)
		os.Exit(1)
	}
	migrator, err := migrate.NewWithSourceInstance("iofs", source, databaseURL)
	if err != nil {
		logger.Error("could not initialize migration runner", "error", err)
		os.Exit(1)
	}
	defer func() {
		if _, closeErr := migrator.Close(); closeErr != nil {
			logger.Error("migration runner close failed", "error", closeErr)
		}
	}()

	if os.Args[1] == "up" {
		err = migrator.Up()
	} else {
		err = migrator.Down()
	}
	if err != nil && !errors.Is(err, migrate.ErrNoChange) {
		logger.Error("migration failed", "direction", os.Args[1])
		os.Exit(1)
	}
	logger.Info("migrations complete", "direction", os.Args[1])
}
