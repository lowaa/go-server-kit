// Package schema holds the DDL for privacy's data subject request tables.
//
// An app does not run it from here: db takes one migration source per
// database, so the app copies DSR into its own numbered migration (the file
// is already in goose's format) and runs dsrtest.StoreSuite against its
// migrated database, which fails if the copy drifts from the SQL the store
// runs.
package schema

import _ "embed"

//go:embed dsr.sql
var DSR string
