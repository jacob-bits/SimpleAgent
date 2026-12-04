// Package migrations embeds the SQL schema applied by the Postgres store.
//
// Files are named <version>_<name>.sql and applied in lexical order inside one
// transaction each; the store records the applied versions in
// schema_migrations.
package migrations

import "embed"

// FS holds the migration files.
//
//go:embed *.sql
var FS embed.FS
