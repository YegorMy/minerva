package answerexec

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/runner"
)

var errNotExist = os.ErrNotExist

func join(dir, name string) string { return filepath.Join(dir, name) }

func lstat(dir, name string) (os.FileInfo, error) { return os.Lstat(join(dir, name)) }

const (
	typeStarted  = "attempt_started"
	typeFinished = "attempt_finished"

	// Journal statuses of an attempt.
	stAccepted      = "accepted"
	stFailed        = "failed"
	stProtocolError = "protocol_error"
	stUnknown       = "unknown"
	stCancelled     = "cancelled"

	// Error classes of protocol errors and recovered attempts.
	ClassInvalidAnswer       = "invalid_answer"
	ClassDuplicateCitation   = "duplicate_citation"
	ClassUnresolvedAfterStop = "unresolved_after_restart"
)

// Started is written, fsynced, before the model is called.
type Started struct {
	Schema        string `json:"schema"`
	Type          string `json:"type"`
	TaskID        string `json:"task_id"`
	AttemptID     string `json:"attempt_id"`
	CaseID        string `json:"case_id"`
	Arm           string `json:"arm"`
	ReplicateID   string `json:"replicate_id"`
	Fingerprint   string `json:"fingerprint"`
	RequestSHA256 string `json:"request_sha256"`
	PayloadSHA256 string `json:"payload_sha256"`
	ConfigSHA256  string `json:"config_sha256"`
	StartedAt     string `json:"started_at"`
}

// Finished is the terminal row of an attempt.
type Finished struct {
	Schema           string              `json:"schema"`
	Type             string              `json:"type"`
	AttemptID        string              `json:"attempt_id"`
	Status           string              `json:"status"`
	ErrorClass       string              `json:"error_class"`
	RunnerUsage      runner.Usage        `json:"runner_usage"`
	Provider         string              `json:"provider"`
	Model            string              `json:"model"`
	ActualModel      string              `json:"actual_model"`
	ElapsedMS        int64               `json:"elapsed_ms"`
	HTTPStatus       *int                `json:"http_status"`
	DiagnosticDetail string              `json:"diagnostic_detail"`
	Cost             artifact.CostRecord `json:"cost"`
	OutputRef        string              `json:"output_ref"` // runner-ok attempts only: the payload file
	OutputSHA256     string              `json:"output_sha256"`
}

func (s Started) validate() error {
	if s.Schema != JournalSchema || s.Type != typeStarted || !artifact.IsSHA256(s.TaskID) || artifact.SafeRel(s.AttemptID) != nil ||
		s.CaseID == "" || s.Arm == "" || s.ReplicateID == "" || !artifact.IsSHA256(s.Fingerprint) || !artifact.IsSHA256(s.RequestSHA256) ||
		!artifact.IsSHA256(s.PayloadSHA256) || !artifact.IsSHA256(s.ConfigSHA256) || s.StartedAt == "" {
		return fmt.Errorf("%w: bad answer attempt_started row", artifact.ErrFormat)
	}
	return nil
}

func (f Finished) validate() error {
	if f.Schema != JournalSchema || f.Type != typeFinished || f.AttemptID == "" || f.Provider == "" || f.Model == "" || f.ElapsedMS < 0 ||
		len(f.DiagnosticDetail) > 512 || (f.HTTPStatus != nil && (*f.HTTPStatus < 100 || *f.HTTPStatus > 599)) {
		return fmt.Errorf("%w: bad answer attempt_finished row", artifact.ErrFormat)
	}
	hasOut := f.OutputRef != "" || f.OutputSHA256 != ""
	if hasOut && (artifact.SafeRel(f.OutputRef) != nil || !artifact.IsSHA256(f.OutputSHA256)) {
		return fmt.Errorf("%w: bad answer output reference", artifact.ErrFormat)
	}
	switch f.Status {
	case stAccepted, stProtocolError:
		if !hasOut || (f.Status == stProtocolError && f.ErrorClass == "") {
			return fmt.Errorf("%w: accepted and protocol_error rows need an output file", artifact.ErrFormat)
		}
		if f.Status == stAccepted && f.ErrorClass != "" {
			return fmt.Errorf("%w: accepted row with an error class", artifact.ErrFormat)
		}
	case stFailed, stUnknown, stCancelled:
		if hasOut || f.ErrorClass == "" {
			return fmt.Errorf("%w: non-ok row needs an error class and no output", artifact.ErrFormat)
		}
	default:
		return fmt.Errorf("%w: bad attempt status", artifact.ErrFormat)
	}
	return nil
}

// journal is the single append-only writer; it holds an exclusive flock for its lifetime and
// repairs a torn last line only after owning the lock.
type journal struct {
	mu       sync.Mutex
	f        *os.File
	repaired *artifact.TornTail
}

func openJournal(dir string) (*journal, error) {
	if err := os.MkdirAll(dir, artifact.DirMode); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(join(dir, JournalName), os.O_RDWR|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, artifact.FileMode)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("answerexec: another process holds the run: %w", err)
	}
	j := &journal{f: f}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > defaultLimits.JournalBytes {
		f.Close()
		return nil, fmt.Errorf("%w: unusable journal file", artifact.ErrFormat)
	}
	raw := make([]byte, st.Size())
	if _, err := f.ReadAt(raw, 0); err != nil && st.Size() > 0 {
		f.Close()
		return nil, err
	}
	if _, torn, serr := artifact.SplitLines(raw); serr == nil && len(torn) > 0 {
		off := int64(len(raw) - len(torn))
		tt := artifact.TornTail{Offset: off, Length: len(torn), SHA256: artifact.SHA256Hex(torn)}
		row, _ := artifact.JSONLine(map[string]any{"schema": JournalSchema, "type": "journal_tail_repaired", "torn_tail": tt})
		if err := appendDiag(dir, row); err != nil {
			f.Close()
			return nil, err
		}
		if err := f.Truncate(off); err != nil {
			f.Close()
			return nil, err
		}
		_ = f.Sync()
		j.repaired = &tt
	}
	return j, nil
}

func appendDiag(dir string, row []byte) error {
	df, err := os.OpenFile(join(dir, DiagName), os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, artifact.FileMode)
	if err != nil {
		return err
	}
	defer df.Close()
	if _, err := df.Write(row); err != nil {
		return err
	}
	return df.Sync()
}

func (j *journal) close() error { return j.f.Close() }

func (j *journal) append(v any) error {
	line, err := artifact.JSONLine(v)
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

func (j *journal) appendStarted(s Started) error {
	s.Schema, s.Type = JournalSchema, typeStarted
	if err := s.validate(); err != nil {
		return err
	}
	return j.append(s)
}

func (j *journal) appendFinished(f Finished) error {
	f.Schema, f.Type = JournalSchema, typeFinished
	if err := f.validate(); err != nil {
		return err
	}
	return j.append(f)
}

// taskState is the replayed state of one task.
type taskState struct {
	started  []Started
	finished map[string]Finished
	accepted string
}

type journalState struct {
	tasks    map[string]*taskState
	attempts map[string]Started
	torn     *artifact.TornTail
}

func (s *journalState) dangling() []Started {
	var out []Started
	for _, t := range s.tasks {
		for _, a := range t.started {
			if _, ok := t.finished[a.AttemptID]; !ok {
				out = append(out, a)
			}
		}
	}
	return out
}

// readJournal strictly replays the journal (read-only). A missing file is an empty state; an
// unterminated last line is reported in torn and excluded.
func readJournal(dir string, max int64) (*journalState, error) {
	st := &journalState{tasks: map[string]*taskState{}, attempts: map[string]Started{}}
	raw, err := artifact.ReadInside(dir, JournalName, max)
	if os.IsNotExist(err) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	lines, torn, err := artifact.SplitLines(raw)
	if err != nil {
		return nil, err
	}
	if len(torn) > 0 {
		st.torn = &artifact.TornTail{Offset: int64(len(raw) - len(torn)), Length: len(torn), SHA256: artifact.SHA256Hex(torn)}
	}
	for _, l := range lines {
		if runner.ValidateStrictJSON(l, artifact.MaxJSONDepth) != nil {
			return nil, fmt.Errorf("%w: bad answer journal line", artifact.ErrFormat)
		}
		typ := rowType(l)
		switch typ {
		case typeStarted:
			var s Started
			if err := artifact.DecodeStrict(l, &s); err != nil {
				return nil, err
			}
			if err := s.validate(); err != nil {
				return nil, err
			}
			if _, dup := st.attempts[s.AttemptID]; dup {
				return nil, fmt.Errorf("%w: duplicate attempt_started", artifact.ErrFormat)
			}
			st.attempts[s.AttemptID] = s
			t := st.tasks[s.TaskID]
			if t == nil {
				t = &taskState{finished: map[string]Finished{}}
				st.tasks[s.TaskID] = t
			}
			t.started = append(t.started, s)
		case typeFinished:
			var f Finished
			if err := artifact.DecodeStrict(l, &f); err != nil {
				return nil, err
			}
			if err := f.validate(); err != nil {
				return nil, err
			}
			s, ok := st.attempts[f.AttemptID]
			if !ok {
				return nil, fmt.Errorf("%w: attempt_finished without attempt_started", artifact.ErrFormat)
			}
			t := st.tasks[s.TaskID]
			if _, dup := t.finished[f.AttemptID]; dup {
				return nil, fmt.Errorf("%w: conflicting terminal rows for one attempt", artifact.ErrFormat)
			}
			if f.Status == stAccepted {
				if t.accepted != "" {
					return nil, fmt.Errorf("%w: conflicting accepted answers for one task", artifact.ErrFormat)
				}
				t.accepted = f.AttemptID
			}
			t.finished[f.AttemptID] = f
		default:
			return nil, fmt.Errorf("%w: unknown answer journal row type", artifact.ErrFormat)
		}
	}
	return st, nil
}

// rowType extracts the "type" member of a strictly validated JSON object line.
func rowType(line []byte) string {
	var h struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &h) != nil {
		return ""
	}
	return h.Type
}
