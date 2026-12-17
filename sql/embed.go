package sqlfs

import "embed"

// Migrations holds the embedded PostgreSQL goose migration files.
//
//go:embed migrations/*.sql
var Migrations embed.FS
