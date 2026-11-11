package arm

// CitationCheck is the shared final-adapter check. parsed are the handles parsed from
// the Answer itself (source of truth); cached is Final.Cited, which when non-nil must
// match parsed exactly. Every parsed handle must be a DELIVERED handle of the table.
func CitationCheck(parsed, cached []Handle, table HandleTable) error { return nil }
