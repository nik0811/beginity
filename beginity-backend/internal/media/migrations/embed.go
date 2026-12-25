// Package migrations embeds the media service schema. It is applied by
// `media-migrate` into its own schema and migrations table, independently of
// the core API's migrations.
package migrations

import "embed"

//go:embed *.sql
var Files embed.FS
