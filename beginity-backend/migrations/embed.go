package migrations

import "embed"

// Files embeds reviewed SQL migrations into the dedicated migration binary.
//
//go:embed *.sql
var Files embed.FS
