// Package migrations embeds the numbered SQL schema migrations.
package migrations

import "embed"

// FS holds files named NNN_description.sql, applied in order.
//
//go:embed *.sql
var FS embed.FS
