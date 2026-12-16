package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
)

// AutoSelection says which source fragments an automatic quote may come from, for one area.
// The store computes it once per query in one snapshot; both search branches get the same value.
// A nil *AutoSelection means "no restriction" and is not accepted by the Query*Auto methods; a
// non-nil selection with empty lists admits nothing.
//
// A fragment is admitted by the first of: a point decision for its event and revision (Allow says
// yes or no, and a no wins over the lists below); a journal segment holding its ordinal; its
// conversation, for a provider other than aluna. Treat the value as read-only.
type AutoSelection struct {
	ContextID     string // the requested area, canonical
	Segments      []AutoSegment
	Conversations []string // conversations of other providers whose marks are all inside the area
	Points        []AutoPoint
	Fingerprint   string // hex digest of the fields above; stable for equal selections
}

// AutoSegment is a run of one Aluna journal's ordinals, both ends included.
type AutoSegment struct {
	Conversation string
	First, Last  int64
}

// AutoPoint is the decision of the live point marks of one event revision.
type AutoPoint struct {
	EventID  string
	Revision int64
	Allow    bool
}

// NewAutoSelection sorts the lists, joins touching segments and fills the fingerprint.
func NewAutoSelection(contextID string, segments []AutoSegment, conversations []string, points []AutoPoint) *AutoSelection {
	s := &AutoSelection{ContextID: contextID, Segments: slices.Clone(segments), Conversations: slices.Clone(conversations), Points: slices.Clone(points)}
	slices.SortFunc(s.Segments, func(a, b AutoSegment) int {
		if c := strings.Compare(a.Conversation, b.Conversation); c != 0 {
			return c
		}
		return int(a.First - b.First)
	})
	var joined []AutoSegment
	for _, g := range s.Segments {
		if n := len(joined); n > 0 && joined[n-1].Conversation == g.Conversation && g.First <= joined[n-1].Last+1 {
			joined[n-1].Last = max(joined[n-1].Last, g.Last)
			continue
		}
		joined = append(joined, g)
	}
	s.Segments = joined
	slices.Sort(s.Conversations)
	s.Conversations = slices.Compact(s.Conversations)
	slices.SortFunc(s.Points, func(a, b AutoPoint) int {
		if c := strings.Compare(a.EventID, b.EventID); c != 0 {
			return c
		}
		return int(a.Revision - b.Revision)
	})
	raw, _ := json.Marshal([]any{s.ContextID, s.Segments, s.Conversations, s.Points})
	sum := sha256.Sum256(raw)
	s.Fingerprint = hex.EncodeToString(sum[:])
	return s
}
