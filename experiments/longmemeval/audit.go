package longmemeval

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"sort"
	"unicode/utf8"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
)

// MaxAuditErrors caps the number of retained error messages (the count is exact).
const MaxAuditErrors = 100

// StreamDataset decodes the top-level JSON array item by item (one item in memory at a time),
// rejecting unknown fields and trailing data, and returns the sha256 of all bytes of r.
func StreamDataset(r io.Reader, fn func(index int, it RawItem) error) (string, error) {
	h := sha256.New()
	tee := io.TeeReader(r, h)
	dec := json.NewDecoder(tee)
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return "", errors.New("dataset must be a JSON array")
	}
	n := 0
	for dec.More() {
		var it RawItem
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return "", fmt.Errorf("item %d: %w", n, err)
		}
		if !utf8.Valid(raw) {
			return "", fmt.Errorf("item %d: invalid UTF-8 in the raw dataset bytes", n)
		}
		if err := checkEscapes(raw); err != nil {
			return "", fmt.Errorf("item %d: %w", n, err)
		}
		sd := json.NewDecoder(bytes.NewReader(raw))
		sd.DisallowUnknownFields()
		if err := sd.Decode(&it); err != nil {
			return "", fmt.Errorf("item %d: %w", n, err)
		}
		if err := fn(n, it); err != nil {
			return "", fmt.Errorf("item %d: %w", n, err)
		}
		n++
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim(']') {
		return "", errors.New("dataset array not closed")
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", errors.New("trailing data after dataset array")
	}
	if _, err := io.Copy(io.Discard, tee); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SessionOrder returns the stable import order of a haystack: indexes sorted by (normal time,
// haystack ordinal), and the parsed times. It fails on any unparsable date.
func SessionOrder(dates []string) ([]int, []SessionTime, error) {
	times := make([]SessionTime, len(dates))
	for i, d := range dates {
		t, err := ParseTime(d, TimeBasisSession)
		if err != nil {
			return nil, nil, fmt.Errorf("session %d: %w", i, err)
		}
		times[i] = t
	}
	order := make([]int, len(dates))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return times[order[a]].Normal < times[order[b]].Normal })
	return order, times, nil
}

// Auditor accumulates the no-model audit. Add never skips input silently: every anomaly that
// would block an export is counted in ErrorCount and (up to MaxAuditErrors) described.
type Auditor struct {
	a        Audit
	qids     map[string]bool
	sids     map[string]bool
	contents map[[32]byte]bool
	byBody   map[[32]byte]bool
	byDated  map[[32]byte]bool
	first    bool
}

// NewAuditor returns an empty auditor.
func NewAuditor() *Auditor {
	return &Auditor{a: Audit{Schema: AuditSchema, Roles: map[string]int{}, TypeCounts: map[string]int{},
		AnswerTypes: map[string]int{}}, qids: map[string]bool{}, sids: map[string]bool{},
		contents: map[[32]byte]bool{}, byBody: map[[32]byte]bool{}, byDated: map[[32]byte]bool{}, first: true}
}

func (u *Auditor) fail(format string, a ...any) {
	u.a.ErrorCount++
	if len(u.a.Errors) < MaxAuditErrors {
		u.a.Errors = append(u.a.Errors, fmt.Sprintf(format, a...))
	}
}

func jsonKind(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "missing"
	}
	switch raw[0] {
	case '"':
		return "string"
	case '{':
		return "object"
	case '[':
		return "array"
	case 't', 'f':
		return "bool"
	case 'n':
		return "null"
	}
	return "number"
}

// Add audits one item.
func (u *Auditor) Add(it RawItem) {
	a := &u.a
	a.Questions++
	if u.qids[it.QuestionID] {
		u.fail("duplicate question id %q", it.QuestionID)
	}
	u.qids[it.QuestionID] = true
	if err := it.Validate(); err != nil {
		a.LengthMismatches++
		u.fail("%v", err)
	}
	a.TypeCounts[it.QuestionType]++
	if it.IsAbstention() {
		a.AbstentionCount++
	}
	a.AnswerTypes[jsonKind(it.Answer)]++
	qt, qerr := ParseTime(it.QuestionDate, TimeBasisQuery)
	if qerr != nil {
		a.UnparsedDates++
		u.fail("question %q: question_date: %v", it.QuestionID, qerr)
	}
	n := len(it.HaystackSessions)
	if u.first || n < a.MinSessionsPerQ {
		a.MinSessionsPerQ = n
	}
	u.first = false
	if n > a.MaxSessionsPerQ {
		a.MaxSessionsPerQ = n
	}
	a.Sessions += n
	// Dates and order (only when lists agree).
	if len(it.HaystackDates) == n {
		times := make([]SessionTime, n)
		ok := true
		for i, d := range it.HaystackDates {
			t, err := ParseTime(d, TimeBasisSession)
			if err != nil {
				ok = false
				if errors.Is(err, errWeekday) {
					a.WeekdayMismatches++
				} else {
					a.UnparsedDates++
				}
				u.fail("question %q session %d: date: %v", it.QuestionID, i, err)
				continue
			}
			times[i] = t
		}
		if ok {
			order, _, _ := SessionOrder(it.HaystackDates)
			moved := 0
			for pos, idx := range order {
				if pos != idx {
					moved++
				}
			}
			if moved > 0 {
				a.UnorderedHaystacks++
				a.SessionsMoved += moved
			}
			if qerr == nil {
				for _, t := range times {
					if t.Normal > qt.Normal {
						a.SessionsAfterQuestion++
					}
				}
			}
		}
	}
	// Answer sessions.
	idset := map[string]bool{}
	for _, id := range it.HaystackSessionIDs {
		idset[id] = true
	}
	for _, id := range it.AnswerSessionIDs {
		if !idset[id] {
			a.AnswerSessionsMissing++
		}
	}
	// Sessions and turns.
	seenInQ := map[string]bool{}
	for si, sess := range it.HaystackSessions {
		var sid, date string
		if si < len(it.HaystackSessionIDs) {
			sid = it.HaystackSessionIDs[si]
		}
		if si < len(it.HaystackDates) {
			date = it.HaystackDates[si]
		}
		if sid == "" {
			u.fail("question %q session %d: empty session id", it.QuestionID, si)
		}
		if seenInQ[sid] {
			a.DuplicateIDsInQ++
		}
		seenInQ[sid] = true
		a.SessionOccurrences++
		u.sids[sid] = true
		if len(sess) == 0 {
			a.EmptySessions++
			u.fail("question %q session %d: empty session", it.QuestionID, si)
		}
		var sbytes int64
		h := sha256.New()  // id + date + body
		hb := sha256.New() // body only
		hd := sha256.New() // date + body
		h.Write([]byte(sid))
		h.Write([]byte{0})
		h.Write([]byte(date))
		hd.Write([]byte(date))
		hd.Write([]byte{0})
		for ti, t := range sess {
			a.Turns++
			a.Roles[t.Role]++
			if t.Role != "user" && t.Role != "assistant" {
				u.fail("question %q session %d turn %d: unsupported role %q", it.QuestionID, si, ti, t.Role)
			}
			l := int64(len(t.Content))
			sbytes += l
			a.UTF8Bytes += l
			if l > a.MaxTurnBytes {
				a.MaxTurnBytes = l
			}
			if l == 0 {
				a.EmptyTurns++
				u.fail("question %q session %d turn %d: empty content", it.QuestionID, si, ti)
			}
			if !utf8.ValidString(t.Content) {
				a.InvalidUTF8Turns++
				u.fail("question %q session %d turn %d: invalid UTF-8", it.QuestionID, si, ti)
			}
			if bytes.ContainsRune([]byte(t.Content), utf8.RuneError) {
				a.ReplacementChars++
			}
			if l > DefaultSegmentBytes {
				a.OversizedTurns++
			}
			if t.HasAnswer != nil && *t.HasAnswer {
				a.HasAnswerTurns++
			}
			cl, _ := json.Marshal(len(t.Content))
			for _, w := range []io.Writer{h, hb, hd} {
				w.Write([]byte{1})
				w.Write([]byte(t.Role))
				w.Write([]byte{0})
				w.Write(cl)
				w.Write([]byte{0})
				w.Write([]byte(t.Content))
			}
		}
		if sbytes > a.MaxSessionBytes {
			a.MaxSessionBytes = sbytes
		}
		for hh, set := range map[hash.Hash]map[[32]byte]bool{h: u.contents, hb: u.byBody, hd: u.byDated} {
			var k [32]byte
			copy(k[:], hh.Sum(nil))
			set[k] = true
		}
	}
}

// DefaultSegmentBytes mirrors segment.DefaultSegmentBytes for the informational oversize count.
const DefaultSegmentBytes = 16384

// Finish returns the audit report.
func (u *Auditor) Finish(datasetSHA string) Audit {
	a := u.a
	a.DatasetSHA256 = datasetSHA
	a.UniqueQuestionIDs = len(u.qids)
	a.UniqueSessionIDs = len(u.sids)
	a.UniqueSessionContents = len(u.contents)
	a.UniqueSessionBodies = len(u.byBody)
	a.UniqueSessionDatedBodies = len(u.byDated)
	return a
}

// Public returns the audit without evaluator-side fields and without messages (which name
// original ids).
func (a Audit) Public() Audit {
	a.TypeCounts, a.AnswerTypes, a.AbstentionCount, a.Errors = nil, nil, 0, nil
	a.HasAnswerTurns, a.AnswerSessionsMissing = 0, 0 // evidence-derived: private audit only
	return a
}

// MarshalIndented renders any value as stable indented JSON with a trailing newline.
func MarshalIndented(v any) ([]byte, error) {
	b, err := artifact.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, b, "", " "); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}

// checkEscapes rejects unpaired \uD800-\uDFFF escapes inside raw JSON, which encoding/json would
// silently replace with U+FFFD. Backslashes occur only inside strings of valid JSON.
func checkEscapes(raw []byte) error {
	hex4 := func(i int) (int, bool) {
		if i+4 > len(raw) {
			return 0, false
		}
		v := 0
		for _, c := range raw[i : i+4] {
			switch {
			case c >= '0' && c <= '9':
				v = v<<4 | int(c-'0')
			case c >= 'a' && c <= 'f':
				v = v<<4 | int(c-'a'+10)
			case c >= 'A' && c <= 'F':
				v = v<<4 | int(c-'A'+10)
			default:
				return 0, false
			}
		}
		return v, true
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		if i+1 >= len(raw) {
			return errors.New("dangling escape")
		}
		if raw[i+1] != 'u' {
			i++
			continue
		}
		v, ok := hex4(i + 2)
		if !ok {
			return errors.New("malformed \\u escape")
		}
		switch {
		case v >= 0xD800 && v <= 0xDBFF:
			lo, ok := 0, false
			if i+7 < len(raw) && raw[i+6] == '\\' && raw[i+7] == 'u' {
				lo, ok = hex4(i + 8)
			}
			if !ok || lo < 0xDC00 || lo > 0xDFFF {
				return errors.New("unpaired high surrogate escape")
			}
			i += 11
		case v >= 0xDC00 && v <= 0xDFFF:
			return errors.New("unpaired low surrogate escape")
		default:
			i += 5
		}
	}
	return nil
}
