package artifact

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"aluna/minerva/runner"
)

// Journal constants.
const (
	JournalSchema = "e1-extraction-journal/2"
	JournalName   = "journal.jsonl"
	DiagName      = "diagnostics.jsonl"

	TypeAttemptStarted  = "attempt_started"
	TypeAttemptFinished = "attempt_finished"

	// DetailUnresolvedAfterRestart marks the unknown row written for a dangling start.
	DetailUnresolvedAfterRestart = "unresolved_after_restart"

	maxJournal = 1 << 30
)

// AttemptStarted is written (and fsynced) before dispatch, after the budget reservation.
type AttemptStarted struct {
	Schema           string `json:"schema"`
	Type             string `json:"type"`
	TaskID           string `json:"task_id"`
	AttemptID        string `json:"attempt_id"`
	Arm              string `json:"arm"`
	ReplicateID      string `json:"replicate_id"`
	SegmentID        string `json:"segment_id"`
	BackendProfileID string `json:"backend_profile_id"`
	ConfigSHA256     string `json:"config_sha256"`
	RequestSHA256    string `json:"request_sha256"`
	Fingerprint      string `json:"fingerprint"`
	StartedAt        string `json:"started_at"`
}

// Rejection is a whole-record rejection reason.
type Rejection struct {
	Index      int    `json:"index"`
	ReasonCode string `json:"reason_code"`
}

// AttemptResult references the published, fsynced files of an ok attempt. Refs are relative
// to the run directory.
type AttemptResult struct {
	OutputRef        string      `json:"output_ref"`
	OutputSHA256     string      `json:"output_sha256"`
	RecordsRef       string      `json:"records_ref"`
	RecordsSHA256    string      `json:"records_sha256"`
	ProvenanceRef    string      `json:"provenance_ref"`
	ProvenanceSHA256 string      `json:"provenance_sha256"`
	Admitted         int         `json:"admitted"`
	Rejected         []Rejection `json:"rejected"`
	Flagged          int         `json:"flagged"`
}

// AttemptFinished is the terminal row of an attempt.
type AttemptFinished struct {
	Schema      string        `json:"schema"`
	Type        string        `json:"type"`
	AttemptID   string        `json:"attempt_id"`
	Status      runner.Status `json:"status"`
	ErrorCode   string        `json:"error_code"`
	Detail      string        `json:"detail"`
	RunnerUsage runner.Usage  `json:"runner_usage"`
	Provider    string        `json:"provider"`
	Model       string        `json:"model"`
	ActualModel string        `json:"actual_model"`
	ElapsedMS   int64         `json:"elapsed_ms"`
	// Bounded runner diagnostics (never response bodies): HTTP status when the failure had one,
	// and the short runner detail string.
	HTTPStatus       *int           `json:"http_status"`
	DiagnosticDetail string         `json:"diagnostic_detail"`
	Cost             CostRecord     `json:"cost"`
	Result           *AttemptResult `json:"result"`
}

// AttemptDir is the run-relative directory of an attempt's files.
func AttemptDir(attemptID string) string { return "attempts/" + attemptID }

// Validate checks the row's internal consistency.
func (s AttemptStarted) Validate() error {
	if s.Schema != JournalSchema || s.Type != TypeAttemptStarted || !IsSHA256(s.TaskID) || s.AttemptID == "" ||
		SafeRel(s.AttemptID) != nil || (s.Arm != "A" && s.Arm != "B") || s.ReplicateID == "" || s.SegmentID == "" ||
		s.BackendProfileID == "" || !IsSHA256(s.ConfigSHA256) || !IsSHA256(s.RequestSHA256) || !IsSHA256(s.Fingerprint) || s.StartedAt == "" {
		return formatErr("bad attempt_started row")
	}
	return nil
}

// Validate checks the row's internal consistency.
func (f AttemptFinished) Validate() error {
	if f.Schema != JournalSchema || f.Type != TypeAttemptFinished || f.AttemptID == "" || f.Provider == "" || f.Model == "" || f.ElapsedMS < 0 || len(f.DiagnosticDetail) > 512 || (f.HTTPStatus != nil && (*f.HTTPStatus < 100 || *f.HTTPStatus > 599)) {
		return formatErr("bad attempt_finished row")
	}
	switch f.Status {
	case runner.StatusOK:
		r := f.Result
		if f.ErrorCode != "" || r == nil || r.Admitted < 0 || r.Flagged < 0 || r.Flagged > r.Admitted ||
			!IsSHA256(r.OutputSHA256) || !IsSHA256(r.RecordsSHA256) || !IsSHA256(r.ProvenanceSHA256) {
			return formatErr("bad ok result")
		}
		for _, p := range []string{r.OutputRef, r.RecordsRef, r.ProvenanceRef} {
			if SafeRel(p) != nil {
				return formatErr("bad result ref")
			}
		}
		for _, j := range r.Rejected {
			if j.Index < 0 || j.ReasonCode == "" {
				return formatErr("bad rejection")
			}
		}
	case runner.StatusFailed, runner.StatusCancelled, runner.StatusUnknown:
		if f.ErrorCode == "" || f.Result != nil {
			return formatErr("non-ok row needs an error_code and no result")
		}
	default:
		return formatErr("bad status")
	}
	return nil
}

// Journal is the single append-only writer of journal.jsonl. It holds an exclusive flock for
// its lifetime, so a second writer process cannot write the same run.
type Journal struct {
	mu sync.Mutex
	f  *os.File
	// Repaired describes a torn last line that OpenJournal truncated under the lock, or nil.
	Repaired *TornTail
}

// OpenJournal opens (creating) the journal for append and takes the exclusive lock without
// blocking; a second writer gets an error. Only after owning the lock does it read the file:
// an incomplete last line (a crash during append) is truncated away and recorded in
// diagnostics.jsonl (offset, length and sha256 of the bytes actually removed, never the
// bytes), so a stale view can never truncate another writer's acknowledged rows.
func OpenJournal(runDir string) (*Journal, error) {
	if err := os.MkdirAll(runDir, DirMode); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(runDir, JournalName), os.O_RDWR|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, FileMode)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("e1 journal: another process holds the run: %w", err)
	}
	j := &Journal{f: f}
	raw, err := readLimited(f, maxJournal)
	if err == nil {
		// readLimited reads from the current offset (0 for a fresh descriptor).
		_, torn, serr := SplitLines(raw)
		if serr == nil && len(torn) > 0 {
			err = j.repair(runDir, int64(len(raw)-len(torn)), torn)
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return j, nil
}

func (j *Journal) repair(runDir string, offset int64, torn []byte) error {
	tt := TornTail{Offset: offset, Length: len(torn), SHA256: SHA256Hex(torn)}
	diag, err := JSONLine(struct {
		Schema string   `json:"schema"`
		Type   string   `json:"type"`
		File   string   `json:"file"`
		Torn   TornTail `json:"torn_tail"`
	}{JournalSchema, "journal_tail_repaired", JournalName, tt})
	if err != nil {
		return err
	}
	df, err := os.OpenFile(filepath.Join(runDir, DiagName), os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, FileMode)
	if err != nil {
		return err
	}
	_, werr := df.Write(diag)
	if werr == nil {
		werr = df.Sync()
	}
	df.Close()
	if werr != nil {
		return werr
	}
	if err := j.f.Truncate(offset); err != nil {
		return err
	}
	j.Repaired = &tt
	return j.f.Sync()
}

// Close releases the lock.
func (j *Journal) Close() error { return j.f.Close() }

func (j *Journal) append(v any) error {
	line, err := JSONLine(v)
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, err := j.f.Write(line); err != nil {
		return err
	}
	return j.f.Sync()
}

// AppendStarted validates, appends and fsyncs an attempt_started row.
func (j *Journal) AppendStarted(s AttemptStarted) error {
	s.Schema, s.Type = JournalSchema, TypeAttemptStarted
	if err := s.Validate(); err != nil {
		return err
	}
	return j.append(s)
}

// AppendFinished validates, appends and fsyncs an attempt_finished row. For ok rows the
// caller must already have fsynced the result files.
func (j *Journal) AppendFinished(f AttemptFinished) error {
	f.Schema, f.Type = JournalSchema, TypeAttemptFinished
	if f.Result != nil && f.Result.Rejected == nil {
		f.Result.Rejected = []Rejection{}
	}
	if err := f.Validate(); err != nil {
		return err
	}
	return j.append(f)
}

// TornTail describes an incomplete last journal line.
type TornTail struct {
	Offset int64  `json:"offset"`
	Length int    `json:"length"`
	SHA256 string `json:"sha256"`
}

// TaskState is the replayed state of one task.
type TaskState struct {
	TaskID   string
	Started  []AttemptStarted // in journal order
	Finished map[string]AttemptFinished
	Accepted string // attempt id of the first ok, "" if none
}

// JournalState is the replayed journal.
type JournalState struct {
	Tasks    map[string]*TaskState
	Attempts map[string]AttemptStarted
	Order    []string // task ids in first-seen order
	Torn     *TornTail
}

// Dangling lists attempts with attempt_started but no terminal row, in journal order.
func (s *JournalState) Dangling() []AttemptStarted {
	var out []AttemptStarted
	for _, id := range s.Order {
		t := s.Tasks[id]
		for _, a := range t.Started {
			if _, done := t.Finished[a.AttemptID]; !done {
				out = append(out, a)
			}
		}
	}
	return out
}

// ReadJournal strictly replays journal.jsonl. A missing file is an empty state. A last line
// without LF is reported in Torn and excluded; any other defect is an error, notably a
// finished row without a start, a second terminal row for an attempt, a second ok for one
// task (conflicting terminal rows are never resolved best-of), and a start for a task whose
// attempt id was already used.
func ReadJournal(runDir string) (*JournalState, error) {
	return ReadJournalWithLimit(runDir, maxJournal)
}

// ReadJournalWithLimit is ReadJournal with an explicit byte limit on journal.jsonl, enforced
// on the opened file before it is read; over the limit it returns ErrTooLarge.
func ReadJournalWithLimit(runDir string, maxBytes int64) (*JournalState, error) {
	st := &JournalState{Tasks: map[string]*TaskState{}, Attempts: map[string]AttemptStarted{}}
	raw, err := ReadInside(runDir, JournalName, maxBytes)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	lines, torn, err := SplitLines(raw)
	if err != nil {
		return nil, err
	}
	if len(torn) > 0 {
		st.Torn = &TornTail{Offset: int64(len(raw) - len(torn)), Length: len(torn), SHA256: SHA256Hex(torn)}
	}
	for _, l := range lines {
		var head struct {
			Type string `json:"type"`
		}
		if runner.ValidateStrictJSON(l, MaxJSONDepth) != nil || json.Unmarshal(l, &head) != nil {
			return nil, formatErr("bad journal line")
		}
		switch head.Type {
		case TypeAttemptStarted:
			var s AttemptStarted
			if err := DecodeStrict(l, &s); err != nil {
				return nil, err
			}
			if err := s.Validate(); err != nil {
				return nil, err
			}
			if _, dup := st.Attempts[s.AttemptID]; dup {
				return nil, formatErr("duplicate attempt_started")
			}
			st.Attempts[s.AttemptID] = s
			t := st.Tasks[s.TaskID]
			if t == nil {
				t = &TaskState{TaskID: s.TaskID, Finished: map[string]AttemptFinished{}}
				st.Tasks[s.TaskID] = t
				st.Order = append(st.Order, s.TaskID)
			}
			t.Started = append(t.Started, s)
		case TypeAttemptFinished:
			var f AttemptFinished
			if err := DecodeStrict(l, &f); err != nil {
				return nil, err
			}
			if err := f.Validate(); err != nil {
				return nil, err
			}
			s, ok := st.Attempts[f.AttemptID]
			if !ok {
				return nil, formatErr("attempt_finished without attempt_started")
			}
			t := st.Tasks[s.TaskID]
			if _, dup := t.Finished[f.AttemptID]; dup {
				return nil, formatErr("conflicting terminal rows for one attempt")
			}
			if f.Status == runner.StatusOK {
				if t.Accepted != "" {
					return nil, formatErr("conflicting ok results for one task")
				}
				t.Accepted = f.AttemptID
			}
			t.Finished[f.AttemptID] = f
		default:
			return nil, formatErr("unknown journal row type")
		}
	}
	return st, nil
}

// AttemptBundle is the verified file set of an ok attempt.
type AttemptBundle struct {
	Output     []byte
	Records    []Record
	Provenance []Provenance
}

// LoadAttemptBundle returns the verified file set of an ok attempt, or an error. It requires
// the replayed start row (the identity of the task), checks all refs live under the attempt's
// own directory without symlinks, verifies each sha256, strictly parses records and
// provenance and joins them: every record belongs to the started task, arm, replicate,
// segment and attempt, and every citation of every record has exactly one provenance row
// (and there are no others), so a missing or empty provenance file is never a complete bundle.
// Semantic support of the citations is not judged here.
func LoadAttemptBundle(runDir string, s AttemptStarted, f AttemptFinished) (*AttemptBundle, error) {
	return LoadAttemptBundleWithLimits(runDir, s, f, DefaultBundleLimits)
}

// Limits are per-file byte limits for an attempt bundle, applied before parsing.
type Limits struct {
	OutputBytes, RecordsBytes, ProvenanceBytes int64
}

// DefaultBundleLimits is what LoadAttemptBundle and LoadAccepted use.
var DefaultBundleLimits = Limits{OutputBytes: 256 << 20, RecordsBytes: 256 << 20, ProvenanceBytes: 256 << 20}

// LoadAttemptBundleWithLimits is LoadAttemptBundle with explicit limits (W3 reader: output
// 32 KiB, records 8 MiB, provenance 8 MiB). Each limit is enforced on the opened file before
// the file is read; over the limit it returns ErrTooLarge.
func LoadAttemptBundleWithLimits(runDir string, s AttemptStarted, f AttemptFinished, lim Limits) (*AttemptBundle, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if err := f.Validate(); err != nil {
		return nil, err
	}
	if f.Status != runner.StatusOK || f.Result == nil || s.AttemptID != f.AttemptID {
		return nil, formatErr("attempt is not an ok attempt of this start row")
	}
	r := f.Result
	prefix := AttemptDir(f.AttemptID) + "/"
	read := func(ref, sha string, max int64) ([]byte, error) {
		if !strings.HasPrefix(ref, prefix) || len(ref) == len(prefix) {
			return nil, formatErr("result ref outside the attempt directory")
		}
		b, err := ReadInside(runDir, ref, max)
		if err != nil {
			return nil, err
		}
		if SHA256Hex(b) != sha {
			return nil, formatErr("result file hash mismatch")
		}
		return b, nil
	}
	out, err := read(r.OutputRef, r.OutputSHA256, lim.OutputBytes)
	if err != nil {
		return nil, err
	}
	rb, err := read(r.RecordsRef, r.RecordsSHA256, lim.RecordsBytes)
	if err != nil {
		return nil, err
	}
	pb, err := read(r.ProvenanceRef, r.ProvenanceSHA256, lim.ProvenanceBytes)
	if err != nil {
		return nil, err
	}
	recs, err := ReadRecords(rb)
	if err != nil {
		return nil, err
	}
	prov, err := ReadProvenance(pb)
	if err != nil {
		return nil, err
	}
	flagged := 0
	want := map[string]int{} // "unit/citation_index" -> expected once
	for _, rec := range recs {
		if rec.AttemptID != f.AttemptID || rec.TaskID != s.TaskID || rec.Arm != s.Arm || rec.ReplicateID != s.ReplicateID || rec.SegmentID != s.SegmentID {
			return nil, formatErr("record is not bound to the started task and attempt")
		}
		if len(rec.Flags) > 0 {
			flagged++
		}
		for i := range rec.Citations {
			want[fmt.Sprintf("%s/%d", rec.UnitID, i)] = 0
		}
	}
	if len(recs) != r.Admitted || flagged != r.Flagged {
		return nil, formatErr("record counts differ from the journal row")
	}
	for _, p := range prov {
		k := fmt.Sprintf("%s/%d", p.UnitID, p.CitationIndex)
		n, ok := want[k]
		if p.AttemptID != f.AttemptID || !ok || n != 0 {
			return nil, formatErr("provenance row without a matching citation")
		}
		want[k] = 1
	}
	for _, n := range want {
		if n != 1 {
			return nil, formatErr("citation without a provenance row")
		}
	}
	return &AttemptBundle{Output: bytes.Clone(out), Records: recs, Provenance: prov}, nil
}

// LoadAccepted loads the verified bundle of a task's accepted attempt.
func (s *JournalState) LoadAccepted(runDir, taskID string) (*AttemptBundle, error) {
	return s.LoadAcceptedWithLimits(runDir, taskID, DefaultBundleLimits)
}

// LoadAcceptedWithLimits is LoadAccepted with explicit per-file limits.
func (s *JournalState) LoadAcceptedWithLimits(runDir, taskID string, lim Limits) (*AttemptBundle, error) {
	t := s.Tasks[taskID]
	if t == nil || t.Accepted == "" {
		return nil, formatErr("task has no accepted attempt")
	}
	return LoadAttemptBundleWithLimits(runDir, s.Attempts[t.Accepted], t.Finished[t.Accepted], lim)
}
