// Package pricetable parses and validates price-table/1 and implements the pinned price seam
// of the Executor (morpheus.PriceSeam) over it. It reads no file and no service.
package pricetable

import (
	"errors"

	"aluna/minerva/runner"
)

// Version is the document version.
const Version = "price-table/1"

// Table is a validated price table.
type Table struct{}

// Parse validates a price-table/1 document.
func Parse(raw []byte) (*Table, error) { return nil, errors.New("pricetable: not implemented") }

// PriceTableID is the canonical id of the table.
func (t *Table) PriceTableID() string { return "" }

// Reserve computes the reserve of one call.
func (t *Table) Reserve(p runner.Profile, req runner.Request) (int64, error) {
	return 0, errors.New("pricetable: not implemented")
}

// Cost prices measured usage; ok=false means unknown.
func (t *Table) Cost(p runner.Profile, u runner.Usage) (int64, bool) { return 0, false }

// DecimalUSDToPico converts a non-negative decimal USD string to pico dollars.
func DecimalUSDToPico(s string, roundUp bool) (int64, error) {
	return 0, errors.New("pricetable: not implemented")
}
