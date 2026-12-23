package retrieve

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/model"
)

const (
	maxStageFile = 4 << 20
	stageRoot    = "private/retrieval"
)

var taskRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

func stageDir(taskID string) (string, error) {
	if !taskRE.MatchString(taskID) || strings.Contains(taskID, "..") {
		return "", ident.Fail(ident.CodePathEscape, "task id")
	}
	// "/" becomes "--" and a literal "-" becomes "-_" ("_" is outside the task grammar), so
	// distinct task IDs never share a directory.
	return stageRoot + "/" + strings.ReplaceAll(strings.ReplaceAll(taskID, "-", "-_"), "/", "--"), nil
}

type mapEntry struct {
	ID      string           `json:"id"`
	Span    *model.SpanRef   `json:"span,omitempty"`
	Mem     *model.MemoryRef `json:"mem,omitempty"`
	TextSHA ident.SHA256     `json:"text_sha256"`
}

func mapBytes(m CitationMap) ([]byte, error) {
	es := make([]mapEntry, 0, len(m.m))
	for id, t := range m.m {
		es = append(es, mapEntry{ID: string(id), Span: t.Span, Mem: t.Mem, TextSHA: t.TextSHA})
	}
	sort.Slice(es, func(i, j int) bool { return es[i].ID < es[j].ID })
	return marshalCompact(es)
}

// SaveRecord writes payload, map, diagnostics and record as one new private directory. It is
// atomic (staged, then renamed) and never overwrites an existing record.
func SaveRecord(runDir string, pc PackedContext, r RetrievalRecord) error {
	rel, err := stageDir(r.TaskID)
	if err != nil {
		return err
	}
	if ident.HashBytes(pc.Payload) != pc.PayloadSHA {
		return ident.Fail(ident.CodeHashMismatch, "payload")
	}
	mb, err := mapBytes(pc.Map)
	if err != nil {
		return err
	}
	db, err := marshalCompact(pc.Diag)
	if err != nil {
		return err
	}
	r.PayloadSHA, r.MapSHA, r.DiagSHA, r.Reason, r.Delivered = pc.PayloadSHA, ident.HashBytes(mb), ident.HashBytes(db), pc.Reason, pc.Delivered
	rb, err := marshalCompact(r)
	if err != nil {
		return err
	}
	return writeStage(runDir, rel, map[string][]byte{"payload.jsonl": pc.Payload, "map.json": mb, "diag.json": db, "record.json": rb})
}

// confinedParent creates (when absent) and returns the parent directory of rel below runDir.
// Every component below runDir must be a real directory: a symlink is refused, so nothing is
// ever created or written outside the run root.
func confinedParent(runDir, rel string) (string, string, error) {
	parts := strings.Split(rel, "/")
	cur := runDir
	for _, el := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, el)
		st, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			if err := os.Mkdir(cur, artifact.DirMode); err != nil && !os.IsExist(err) {
				return "", "", ident.Fail(ident.CodeUnreadable, rel)
			}
			st, err = os.Lstat(cur)
		}
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return "", "", ident.Fail(ident.CodePathEscape, rel)
		}
	}
	return cur, parts[len(parts)-1], nil
}

// writeStage publishes files as the new directory rel below runDir: staged inside a no-follow
// os.Root of the verified parent, then renamed. It never overwrites.
func writeStage(runDir, rel string, files map[string][]byte) error {
	parent, name, err := confinedParent(runDir, rel)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(parent, name)); err == nil {
		return ident.Fail(ident.CodeExists, rel)
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return ident.Fail(ident.CodeUnreadable, rel)
	}
	defer root.Close()
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return ident.Fail(ident.CodeUnreadable, rel)
	}
	tmp := ".stage-" + hex.EncodeToString(rnd[:])
	if err := root.Mkdir(tmp, artifact.DirMode); err != nil {
		return ident.Fail(ident.CodeUnreadable, rel)
	}
	cleanup := func() { root.RemoveAll(tmp) }
	for fname, data := range files {
		f, err := root.OpenFile(tmp+"/"+fname, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, artifact.FileMode)
		if err != nil {
			cleanup()
			return ident.Fail(ident.CodeUnreadable, rel)
		}
		_, werr := f.Write(data)
		if werr == nil {
			werr = f.Sync()
		}
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			cleanup()
			return ident.Fail(ident.CodeUnreadable, rel)
		}
	}
	if err := artifact.SyncDir(filepath.Join(parent, tmp)); err != nil {
		cleanup()
		return ident.Fail(ident.CodeUnreadable, rel)
	}
	if err := root.Rename(tmp, name); err != nil {
		cleanup()
		return ident.Fail(ident.CodeExists, rel)
	}
	return artifact.SyncDir(parent)
}

// RetrievalFailure is the durable private outcome of a task whose retrieval failed. It carries
// identities and a code only: no query text, no payload, no fabricated empty result.
type RetrievalFailure struct {
	TaskID   string            `json:"task_id"`
	Question question.OpaqueID `json:"question"`
	QuerySHA ident.SHA256      `json:"query_sha256"`
	PolicyID ident.SHA256      `json:"policy_id"`
	StoreID  ident.SHA256      `json:"store_id"`
	Code     ident.Code        `json:"code"`
	Route    string            `json:"route"`
}

const failureFile = "failure.json"

// SaveFailure records a failed task as a new private directory holding failure.json only.
func SaveFailure(runDir string, f RetrievalFailure) error {
	rel, err := stageDir(f.TaskID)
	if err != nil {
		return err
	}
	fb, err := marshalCompact(f)
	if err != nil {
		return err
	}
	return writeStage(runDir, rel, map[string][]byte{failureFile: fb})
}

// LoadFailure re-reads a failed task's outcome.
func LoadFailure(runDir, taskID string) (RetrievalFailure, error) {
	var f RetrievalFailure
	rel, err := stageDir(taskID)
	if err != nil {
		return f, err
	}
	fb, err := ident.ReadBounded(runDir, rel+"/"+failureFile, maxStageFile)
	if err != nil {
		return f, err
	}
	if err := ident.DecodeJSON(fb, &f); err != nil {
		return f, err
	}
	if canon, err := marshalCompact(f); err != nil || !bytes.Equal(canon, fb) || f.TaskID != taskID {
		return f, ident.Fail(ident.CodeHashMismatch, rel+"/"+failureFile)
	}
	return f, nil
}

// TaskState is the durable state of one task in a run directory.
type TaskState string

const (
	TaskSaved  TaskState = "saved"
	TaskFailed TaskState = "retrieval_failed"
	TaskUnrun  TaskState = "unrun"
)

// StateOf distinguishes saved, failed and unrun tasks from what is on disk. Unrun means the
// task directory is confirmed absent; a published outcome that is corrupt, incomplete,
// contradictory or unreadable is an error, never unrun.
func StateOf(runDir, taskID string) (TaskState, error) {
	rel, err := stageDir(taskID)
	if err != nil {
		return "", err
	}
	cur := runDir
	for _, el := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, el)
		st, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			return TaskUnrun, nil
		}
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return "", ident.Fail(ident.CodeUnreadable, rel)
		}
	}
	has := func(name string) (bool, error) {
		_, err := os.Lstat(filepath.Join(cur, name))
		if os.IsNotExist(err) {
			return false, nil
		}
		return err == nil, err
	}
	rec, err1 := has("record.json")
	fail, err2 := has(failureFile)
	switch {
	case err1 != nil || err2 != nil:
		return "", ident.Fail(ident.CodeUnreadable, rel)
	case rec && fail:
		return "", ident.Fail(ident.CodeHashMismatch, rel+" both outcomes")
	case rec:
		if _, _, err := LoadRecord(runDir, taskID); err != nil {
			return "", err
		}
		return TaskSaved, nil
	case fail:
		if _, err := LoadFailure(runDir, taskID); err != nil {
			return "", err
		}
		return TaskFailed, nil
	}
	return "", ident.Fail(ident.CodeUnreadable, rel+" incomplete")
}

// LoadRecord re-reads a record and verifies every SHA and the canonical form of the record file.
func LoadRecord(runDir, taskID string) (PackedContext, RetrievalRecord, error) {
	var zero PackedContext
	rel, err := stageDir(taskID)
	if err != nil {
		return zero, RetrievalRecord{}, err
	}
	read := func(name string) ([]byte, error) { return ident.ReadBounded(runDir, rel+"/"+name, maxStageFile) }
	rb, err := read("record.json")
	if err != nil {
		return zero, RetrievalRecord{}, err
	}
	var r RetrievalRecord
	if err := ident.DecodeJSON(rb, &r); err != nil {
		return zero, r, err
	}
	if canon, err := marshalCompact(r); err != nil || !bytes.Equal(canon, rb) || r.TaskID != taskID {
		return zero, r, ident.Fail(ident.CodeHashMismatch, rel+"/record.json")
	}
	pb, err := read("payload.jsonl")
	if err != nil {
		return zero, r, err
	}
	mb, err := read("map.json")
	if err != nil {
		return zero, r, err
	}
	db, err := read("diag.json")
	if err != nil {
		return zero, r, err
	}
	if ident.HashBytes(pb) != r.PayloadSHA || ident.HashBytes(mb) != r.MapSHA || ident.HashBytes(db) != r.DiagSHA {
		return zero, r, ident.Fail(ident.CodeHashMismatch, rel)
	}
	var es []mapEntry
	var diag PackDiagnostics
	var body payloadFile
	if ident.DecodeJSON(mb, &es) != nil || ident.DecodeJSON(db, &diag) != nil || ident.DecodeJSON(pb, &body) != nil {
		return zero, r, ident.Fail(ident.CodeStrictJSON, rel)
	}
	pc := PackedContext{Payload: pb, PayloadSHA: r.PayloadSHA, Reason: r.Reason, Delivered: r.Delivered, Diag: diag, Included: diag.Included, Map: CitationMap{m: map[ContextID]CitationTarget{}}}
	for _, e := range es {
		t := CitationTarget{Span: e.Span, Mem: e.Mem, TextSHA: e.TextSHA}
		if err := t.Validate(); err != nil {
			return zero, r, err
		}
		pc.Map.m[ContextID(e.ID)] = t
	}
	if len(body.Items) != r.Delivered || len(diag.Included) != r.Delivered {
		return zero, r, ident.Fail(ident.CodeHashMismatch, fmt.Sprintf("%s delivered", rel))
	}
	for i, id := range diag.Included {
		if _, ok := pc.Map.m[id]; !ok || body.Items[i].ID != string(id) {
			return zero, r, ident.Fail(ident.CodeHashMismatch, rel+" map")
		}
	}
	return pc, r, nil
}

type payloadFile struct {
	Items []WireItem `json:"items"`
}
