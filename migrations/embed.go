// Package migrations embeds versioned PostgreSQL schema migrations.
package migrations

import "embed"

// FS contains all SQL up/down migration files for golang-migrate.
//
//go:embed *.sql
var FS embed.FS
