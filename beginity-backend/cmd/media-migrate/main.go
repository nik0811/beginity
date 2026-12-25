// Command media-migrate applies the media service schema (schema "media",
// migrations table media_schema_migrations) independently of core migrations.
package main

import (
	"errors"
	"log/slog"
	"net/url"
	"os"

	"github.com/beginity/backend/internal/config"
	mediamigrations "github.com/beginity/backend/internal/media/migrations"
	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if len(os.Args) != 2 || (os.Args[1] != "up" && os.Args[1] != "down") {
		log.Error("usage: media-migrate <up|down>")
		os.Exit(2)
	}
	env := os.Getenv("APP_ENV")
	dsn := os.Getenv("MEDIA_MIGRATION_DATABASE_URL")
	if err := config.ValidateDatabaseURL(dsn, env); err != nil || env == "" {
		log.Error("APP_ENV and a valid MEDIA_MIGRATION_DATABASE_URL are required")
		os.Exit(1)
	}
	if env == "production" && os.Args[1] == "down" {
		log.Error("down migrations are disabled in production")
		os.Exit(2)
	}
	u, _ := url.Parse(dsn)
	q := u.Query()
	q.Set("x-migrations-table", "media_schema_migrations")
	u.RawQuery = q.Encode()
	src, err := iofs.New(mediamigrations.Files, ".")
	if err != nil {
		log.Error("open migrations", "error", err)
		os.Exit(1)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, u.String())
	if err != nil {
		log.Error("init migrations", "error", err)
		os.Exit(1)
	}
	defer m.Close()
	if os.Args[1] == "up" {
		err = m.Up()
	} else {
		err = m.Down()
	}
	if err != nil && !errors.Is(err, migrate.ErrNoChange) {
		log.Error("migration failed", "error", err)
		os.Exit(1)
	}
	log.Info("media migrations complete", "direction", os.Args[1])
}
