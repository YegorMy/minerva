package retrieve

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/model"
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
	return stageRoot + "/" + strings.ReplaceAll(taskID, "/", "--"), nil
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
	final := filepath.Join(runDir, rel)
	if _, err := os.Lstat(final); err == nil {
		return ident.Fail(ident.CodeExists, rel)
	}
	if err := os.MkdirAll(filepath.Dir(final), artifact.DirMode); err != nil {
		return ident.Fail(ident.CodeUnreadable, rel)
	}
	tmp, err := os.MkdirTemp(filepath.Dir(final), ".stage-")
	if err != nil {
		return ident.Fail(ident.CodeUnreadable, rel)
	}
	for name, data := range map[string][]byte{"payload.jsonl": pc.Payload, "map.json": mb, "diag.json": db, "record.json": rb} {
		if err := artifact.WriteFileSync(filepath.Join(tmp, name), data); err != nil {
			os.RemoveAll(tmp)
			return ident.Fail(ident.CodeUnreadable, rel)
		}
	}
	if err := os.Rename(tmp, final); err != nil {
		os.RemoveAll(tmp)
		return ident.Fail(ident.CodeExists, rel)
	}
	return artifact.SyncDir(filepath.Dir(final))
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
