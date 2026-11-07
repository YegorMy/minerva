// Package migrations contains the versioned SQLite schema shipped with Minerva.
package migrations

import _ "embed"

const Version = 2

//go:embed 001_initial.sql
var Initial string

//go:embed 002_occurrence_order.sql
var occurrenceOrder string

var Ordered = []string{Initial, occurrenceOrder}
