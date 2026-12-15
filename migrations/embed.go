package migrations

import "embed"

// FS embeds all SQL migration scripts for deterministic schema bootstrap.
//
//go:embed *.sql
var FS embed.FS
