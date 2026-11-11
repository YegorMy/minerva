package arm

import "fmt"

// CitationCheck is the shared final-adapter check. parsed are the handles parsed from
// the Answer itself (source of truth); cached is Final.Cited, which when non-nil must
// match parsed exactly. Every parsed handle must be a DELIVERED handle of the table.
func CitationCheck(parsed, cached []Handle, table HandleTable) error {
	if cached != nil {
		if len(cached) != len(parsed) {
			return fmt.Errorf("arm: cached citations differ from the answer")
		}
		for i := range cached {
			if cached[i] != parsed[i] {
				return fmt.Errorf("arm: cached citations differ from the answer")
			}
		}
	}
	for _, h := range parsed {
		if _, ok := table.Resolve(h); !ok {
			return fmt.Errorf("arm: cited handle %q was not delivered", h)
		}
	}
	return nil
}
