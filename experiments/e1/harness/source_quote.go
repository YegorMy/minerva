package harness

import "aluna/minerva/model"

// SourceQuote resolves only current bytes in the explicitly declared context
// scope. Evaluation uses it for private blinded citation review, never to enrich
// the A/B model-visible payload with provenance quotes.
func (s *Snapshot) SourceQuote(ref model.SpanRef, contextIDs []string) (string, error) {
	set, err := contextSet(contextIDs)
	if err != nil || s == nil {
		return "", invalid()
	}
	for id := range set {
		if !s.contexts[id] {
			return "", ErrContextUnavailable
		}
	}
	b, ok := s.spanInScope(ref, set)
	if !ok {
		return "", invalid()
	}
	return string(b), nil
}
