package evaluation

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"time"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/harness"
)

const RetrievalPlanSchema = "e1-retrieval-plan/1"
const maxResultBytes = 64 << 20

var errJSONInvalid = errors.New("invalid persisted JSON")

// Row retains every frozen key, including upstream errors. Question and memory
// are private inputs, never printed by the CLI or included in diagnostics summaries.
type Row struct {
	Key        harness.CaseKey         `json:"key"`
	Status     string                  `json:"status"` // ready|error
	ErrorClass string                  `json:"error_class"`
	Identity   string                  `json:"identity"`
	IndexKey   string                  `json:"index_key"`
	Retrieval  harness.RetrievalResult `json:"retrieval"`
}
type Plan struct {
	Schema         string            `json:"schema"`
	FreezeSHA256   string            `json:"freeze_sha256"`
	ExtractionRuns map[string]string `json:"extraction_runs"`
	Rows           []Row             `json:"rows"`
}
type PrepareOptions struct {
	RunDir, ExtractA, ExtractB string
	Progress                   func(done, total int)
}
type started struct {
	Identity string `json:"identity"`
}
type indexResult struct {
	Status   string             `json:"status"`
	Identity string             `json:"identity"`
	Index    harness.DenseIndex `json:"index"`
}

func sameJSON(a, b any) bool {
	x, e := artifact.Marshal(a)
	y, f := artifact.Marshal(b)
	return e == nil && f == nil && string(x) == string(y)
}
func writeJSON(path string, v any) error {
	b, err := artifact.Marshal(v)
	if err != nil {
		return err
	}
	return publishJSON(path, b)
}
func readJSON(root, rel string, v any) error {
	b, err := artifact.ReadInside(root, rel, maxResultBytes)
	if err != nil {
		return err
	}
	if err = artifact.DecodeStrict(b, v); err != nil {
		if !json.Valid(b) {
			return errors.Join(errJSONInvalid, err)
		}
		return err
	}
	return nil
}

func privateDir(path string) error {
	if path == "" {
		return invalid()
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	s, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !s.IsDir() || s.Mode()&os.ModeSymlink != 0 {
		return invalid()
	}
	return nil
}
func lockedDir(path string) (func(), error) {
	if err := privateDir(path); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(path, ".lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

func loadCorpora(l *Loaded, o PrepareOptions) (map[string]map[string]*harness.ArmCorpus, map[string]string, error) {
	corpora := map[string]map[string]*harness.ArmCorpus{}
	pins := map[string]string{}
	for arm, dir := range map[string]string{"A": o.ExtractA, "B": o.ExtractB} {
		if dir == "" {
			return nil, nil, invalid()
		}
		b, err := artifact.ReadInside(dir, artifact.RunName, 4<<20)
		if err != nil {
			return nil, nil, err
		}
		j, local, err := artifact.ReadWorkRows(dir, 64<<20)
		if err == nil && !local {
			j, err = artifact.ReadInside(dir, artifact.JournalName, 64<<20)
		}
		if err != nil {
			return nil, nil, err
		}
		pins[arm], err = artifact.HashArray("e1-extraction-input/1", artifact.SHA256Hex(b), artifact.SHA256Hex(j))
		if err != nil {
			return nil, nil, err
		}
		pins[arm+"_dir"], err = filepath.Abs(dir)
		if err != nil {
			return nil, nil, err
		}
		corpora[arm] = map[string]*harness.ArmCorpus{}
		for id, snap := range l.Snapshots {
			c, err := harness.ReadArm(harness.ReadArmOptions{RunDir: dir, ExportDir: l.Exports[l.Manifest.OriginalSnapshot].Dir, FreezePath: resolve(l.Dir, l.Manifest.ExtractionFreeze.Path), Arm: arm, Current: snap, ExpectedProfile: l.Manifest.ExtractionProfile})
			if err != nil {
				return nil, nil, err
			}
			corpora[arm][id] = c
		}
	}
	return corpora, pins, nil
}

// Prepare writes a durable retrieval row before the answer stage starts. A local
// embedding/reranking dispatch interrupted by a process loss becomes an explicit
// error on resume; no hidden rerun changes the experiment's outcome. Completed
// rows and indexes are reused only under their exact source/unit/profile identity.
func Prepare(ctx context.Context, l *Loaded, o PrepareOptions) (*Plan, error) {
	corpora, pins, err := loadCorpora(l, o)
	if err != nil {
		return nil, err
	}
	return prepare(ctx, l, o.RunDir, corpora, pins, o.Progress)
}

func prepare(ctx context.Context, l *Loaded, dir string, corpora map[string]map[string]*harness.ArmCorpus, pins map[string]string, progress func(int, int)) (*Plan, error) {
	unlock, err := lockedDir(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	for _, sub := range []string{"indexes", "rows"} {
		if err = privateDir(filepath.Join(dir, sub)); err != nil {
			return nil, err
		}
	}
	header := Plan{Schema: RetrievalPlanSchema, FreezeSHA256: l.SHA256, ExtractionRuns: pins, Rows: []Row{}}
	var old Plan
	if err = readJSON(dir, "RETRIEVAL-RUN.json", &old); errors.Is(err, os.ErrNotExist) {
		err = writeJSON(filepath.Join(dir, "RETRIEVAL-RUN.json"), header)
	} else if err == nil && !sameJSON(header, old) {
		err = invalid()
	}
	if err != nil {
		return nil, err
	}
	var completed Plan
	if e := readJSON(dir, "RETRIEVAL-PLAN.json", &completed); e == nil {
		if e = verifyReceipt(dir, &completed, ""); e != nil {
			return nil, e
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return nil, e
	}
	p := header
	for i, key := range l.Manifest.Schedule {
		if progress != nil {
			progress(i, len(l.Manifest.Schedule))
		}
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		c := l.Cases[key.CaseID]
		snap := l.Snapshots[c.SnapshotID]
		var units []harness.Unit
		if key.Arm == "C" {
			units, err = snap.RawUnits(ctx, c.ContextIDs, l.Manifest.Projection)
		} else {
			units, err = corpora[key.Arm][c.SnapshotID].Select(c.ContextIDs, key.ReplicateID)
		}
		row := Row{Key: key, Status: "error", ErrorClass: "source_unavailable"}
		if err == nil {
			row.IndexKey, err = harness.DenseKey(units, l.Manifest.EmbeddingProfile)
		}
		row.Identity, _ = artifact.HashArray("e1-retrieval-row/1", l.SHA256, key, c, snap.ManifestSHA256(), row.IndexKey, pins)
		rowKey, _ := artifact.HashArray("e1-case-key/1", key)
		rowDir := filepath.Join(dir, "rows", rowKey)
		if e := privateDir(rowDir); e != nil {
			return nil, e
		}
		var prior Row
		if e := readRow(rowDir, &prior); e == nil {
			if prior.Identity != row.Identity || prior.Key != key || prior.IndexKey != row.IndexKey {
				return nil, invalid()
			}
			if e = validateRow(l, prior); e != nil {
				return nil, e
			}
			p.Rows = append(p.Rows, prior)
			continue
		} else if errors.Is(e, errJSONInvalid) {
			// A torn terminal must never re-dispatch. Preserve it as evidence;
			// publish a distinct conservative terminal under the frozen identity.
			row.ErrorClass = "retrieval_interrupted"
			if e = writeJSON(filepath.Join(rowDir, "RECOVERED.json"), row); e != nil {
				return nil, e
			}
			p.Rows = append(p.Rows, row)
			continue
		} else if !errors.Is(e, os.ErrNotExist) {
			return nil, e
		}
		if err != nil {
			if e := writeJSON(filepath.Join(rowDir, "RESULT.json"), row); e != nil {
				return nil, e
			}
			p.Rows = append(p.Rows, row)
			continue
		}
		var marker started
		if e := readJSON(rowDir, "STARTED.json", &marker); e == nil {
			if marker.Identity != row.Identity {
				return nil, invalid()
			}
			row.ErrorClass = "retrieval_interrupted"
		} else if errors.Is(e, errJSONInvalid) {
			row.ErrorClass = "retrieval_interrupted"
		} else if !errors.Is(e, os.ErrNotExist) {
			return nil, e
		} else {
			if e = writeJSON(filepath.Join(rowDir, "STARTED.json"), started{row.Identity}); e != nil {
				return nil, e
			}
			idx, e := obtainIndex(ctx, l, dir, row.IndexKey, units)
			if e != nil {
				row.ErrorClass = "embedding_failed"
			} else {
				callCtx, cancel := context.WithTimeout(ctx, time.Duration(l.Manifest.RetrievalTimeoutMS)*time.Millisecond)
				row.Retrieval, e = harness.Retrieve(callCtx, idx, c.Question, l.Embedder, l.Reranker, l.Manifest.SearchProfile)
				cancel()
				if e != nil {
					row.ErrorClass = "retrieval_failed"
				} else {
					row.Status = "ready"
					row.ErrorClass = ""
				}
			}
		}
		if e := writeJSON(filepath.Join(rowDir, "RESULT.json"), row); e != nil {
			return nil, e
		}
		p.Rows = append(p.Rows, row)
	}
	if progress != nil {
		progress(len(l.Manifest.Schedule), len(l.Manifest.Schedule))
	}
	if err = sealPlan(dir, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func obtainIndex(ctx context.Context, l *Loaded, root, key string, units []harness.Unit) (harness.DenseIndex, error) {
	dir := filepath.Join(root, "indexes", key)
	if err := privateDir(dir); err != nil {
		return harness.DenseIndex{}, err
	}
	var result indexResult
	if err := readJSON(dir, "RESULT.json", &result); err == nil {
		if result.Identity != key || result.Status != "ready" {
			return result.Index, invalid()
		}
		return result.Index, harness.ValidateDense(result.Index, units, l.Manifest.EmbeddingProfile)
	} else if !errors.Is(err, os.ErrNotExist) {
		return result.Index, err
	}
	var marker started
	if err := readJSON(dir, "STARTED.json", &marker); err == nil {
		return result.Index, invalid()
	} else if !errors.Is(err, os.ErrNotExist) {
		return result.Index, err
	}
	if err := writeJSON(filepath.Join(dir, "STARTED.json"), started{key}); err != nil {
		return result.Index, err
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(l.Manifest.IndexTimeoutMS)*time.Millisecond)
	defer cancel()
	idx, err := harness.BuildDense(callCtx, units, l.Embedder, l.Manifest.EmbeddingProfile)
	result = indexResult{Identity: key, Status: "ready", Index: idx}
	if err != nil {
		result.Status = "error"
	}
	if e := writeJSON(filepath.Join(dir, "RESULT.json"), result); e != nil {
		return idx, e
	}
	return idx, err
}

func validateRow(l *Loaded, row Row) error {
	if !artifact.IsSHA256(row.Identity) {
		return invalid()
	}
	if row.Status == "error" {
		switch row.ErrorClass {
		case "source_unavailable", "retrieval_interrupted", "embedding_failed", "retrieval_failed":
			return nil
		}
		return invalid()
	}
	if row.Status != "ready" || row.ErrorClass != "" || !artifact.IsSHA256(row.IndexKey) {
		return invalid()
	}
	c := l.Cases[row.Key.CaseID]
	if c.ID == "" {
		return invalid()
	}
	_, err := harness.PrepareAnswer(harness.AnswerOptions{TaskID: "verify", AttemptID: "verify", Question: c.Question, Packed: row.Retrieval.Packed, Profile: l.Manifest.AnswerProfile, Current: l.Snapshots[c.SnapshotID], ContextIDs: c.ContextIDs})
	return err
}

// ReadPlan verifies complete schedule, freeze binding and source validity without
// dispatch, creating files, or touching extraction/answer writers.
func ReadPlan(l *Loaded, dir, expectedReceiptSHA256 string) (*Plan, error) {
	if !artifact.IsSHA256(expectedReceiptSHA256) {
		return nil, invalid()
	}
	var p, header Plan
	if err := readJSON(dir, "RETRIEVAL-PLAN.json", &p); err != nil {
		return nil, err
	}
	if err := verifyReceipt(dir, &p, expectedReceiptSHA256); err != nil {
		return nil, err
	}
	if err := readJSON(dir, "RETRIEVAL-RUN.json", &header); err != nil {
		return nil, err
	}
	if p.Schema != RetrievalPlanSchema || p.FreezeSHA256 != l.SHA256 || len(p.Rows) != len(l.Manifest.Schedule) || header.Schema != p.Schema || header.FreezeSHA256 != p.FreezeSHA256 || !reflect.DeepEqual(header.ExtractionRuns, p.ExtractionRuns) || len(header.Rows) != 0 {
		return nil, invalid()
	}
	corpora, pins, err := loadCorpora(l, PrepareOptions{ExtractA: p.ExtractionRuns["A_dir"], ExtractB: p.ExtractionRuns["B_dir"]})
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(pins, p.ExtractionRuns) {
		return nil, invalid()
	}
	for i, row := range p.Rows {
		if row.Key != l.Manifest.Schedule[i] {
			return nil, invalid()
		}
		if err := validateRow(l, row); err != nil {
			return nil, err
		}
		c := l.Cases[row.Key.CaseID]
		snap := l.Snapshots[c.SnapshotID]
		var units []harness.Unit
		if row.Key.Arm == "C" {
			units, err = snap.RawUnits(context.Background(), c.ContextIDs, l.Manifest.Projection)
		} else {
			units, err = corpora[row.Key.Arm][c.SnapshotID].Select(c.ContextIDs, row.Key.ReplicateID)
		}
		indexKey := ""
		if err == nil {
			indexKey, err = harness.DenseKey(units, l.Manifest.EmbeddingProfile)
		}
		identity, _ := artifact.HashArray("e1-retrieval-row/1", l.SHA256, row.Key, c, snap.ManifestSHA256(), indexKey, pins)
		if row.IndexKey != indexKey || row.Identity != identity {
			return nil, invalid()
		}
		rowKey, _ := artifact.HashArray("e1-case-key/1", row.Key)
		var stored Row
		if e := readRow(filepath.Join(dir, "rows", rowKey), &stored); e != nil {
			return nil, e
		}
		if !sameJSON(stored, row) {
			return nil, invalid()
		}
		if row.Status == "ready" {
			if err != nil {
				return nil, invalid()
			}
			var ir indexResult
			if e := readJSON(dir, filepath.Join("indexes", indexKey, "RESULT.json"), &ir); e != nil {
				return nil, e
			}
			if ir.Identity != indexKey || ir.Status != "ready" || harness.ValidateDense(ir.Index, units, l.Manifest.EmbeddingProfile) != nil {
				return nil, invalid()
			}
			byID := map[string]harness.Unit{}
			for _, u := range units {
				byID[u.ID] = u
			}
			selected := make([]harness.Unit, len(row.Retrieval.DenseIDs))
			if len(selected) != min(len(units), 50) || len(row.Retrieval.DenseScores) != len(selected) {
				return nil, invalid()
			}
			for j, id := range row.Retrieval.DenseIDs {
				u, ok := byID[id]
				if !ok {
					return nil, invalid()
				}
				selected[j] = u
				delete(byID, id)
			}
			packed, e := harness.Pack(selected, row.Retrieval.RerankScores, harness.MaxMemoryBytes)
			if e != nil || !sameJSON(packed, row.Retrieval.Packed) {
				return nil, invalid()
			}
		}
	}
	return &p, nil
}
