// Package migrations contains the versioned SQLite schema shipped with Minerva.
package migrations

import _ "embed"

const Version = 4

//go:embed 001_initial.sql
var Initial string

//go:embed 002_occurrence_order.sql
var occurrenceOrder string

//go:embed 003_contexts.sql
var contexts string

//go:embed 004_index.sql
var index string

var Ordered = []string{Initial, occurrenceOrder, contexts, index}
