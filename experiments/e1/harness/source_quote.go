package harness

import "github.com/YegorMy/minerva/model"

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

// SourceContext returns the complete current part containing a valid citation.
// The window is independent of the cited offsets. It refuses to expand across
// invisible bytes, including slices outside the supplied contexts.
func (s *Snapshot) SourceContext(ref model.SpanRef, contextIDs []string) (string, error) {
	if _, err := s.SourceQuote(ref, contextIDs); err != nil {
		return "", err
	}
	p := s.parts[partKey{ref.EventID, ref.Revision, ref.PartIndex}]
	ref.Start, ref.End = 0, len(p.text)
	return s.SourceQuote(ref, contextIDs)
}
