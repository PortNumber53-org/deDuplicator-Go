// Package migrations embeds the SQL schema migrations so the binary can apply
// them from any working directory.
package migrations

import "embed"

// FS holds the migration files that are compiled into the binary.
//
//go:embed *.sql
var FS embed.FS
