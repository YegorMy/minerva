package longmemeval

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/segment"
)

// ImporterVersion identifies this importer in the manifest.
const ImporterVersion = "lme-importer/1"

// Pinned dataset (RFC-013, SOURCE.txt / EXPECTED.sha256).
var PinnedDataset = DatasetPin{Repo: "xiaowu0162/longmemeval-cleaned", Revision: "98d7416c24c778c2fee6e6f3006e7a073259d48f",
	File: DatasetFile, SHA256: "d6f21ea9d60a0d56f34a05b609c79c88a451d2ae03597821ea3d5a9678c3a442"}

// DatasetVariantFiles maps a variant name to its file in the pinned repo revision. S is the
// default and the only variant whose sha256 is pinned in code.
var DatasetVariantFiles = map[string]string{"s": DatasetFile, "m": "longmemeval_m_cleaned.json"}

// DatasetPinFor returns the pin of a dataset variant ("" means "s"). S is PinnedDataset; its sha256
// may be omitted or must match. Any other variant needs the operator's expected sha256, so the
// file is still verified against an explicit pin.
func DatasetPinFor(variant, sha256 string) (DatasetPin, error) {
	if variant == "" {
		variant = "s"
	}
	file, ok := DatasetVariantFiles[variant]
	if !ok {
		return DatasetPin{}, fmt.Errorf("unknown dataset variant %q (want s or m)", variant)
	}
	pin := PinnedDataset
	if variant == "s" {
		if sha256 != "" && sha256 != pin.SHA256 {
			return DatasetPin{}, errors.New("the S variant sha256 is pinned; omit --dataset-sha256")
		}
		return pin, nil
	}
	if sha256 == "" {
		return DatasetPin{}, fmt.Errorf("variant %q needs --dataset-sha256", variant)
	}
	pin.File, pin.SHA256 = file, sha256
	return pin, nil
}

// Output file names below the root.
const (
	PublicDir       = "public"
	PrivateDir      = "private"
	ManifestFile    = "manifest.json"
	QuestionsFile   = "questions.jsonl"
	PublicAuditFile = "audit.json"
	PrivateMapFile  = "private-map.jsonl"
	SecretFile      = "id-secret.hex"
	PlanFile        = "sample-plan.json"
	PrivateAudit    = "audit-private.json"
)

// ImportOptions drives ImportAll.
type ImportOptions struct {
	Items           []RawItem // the selected questions, already read from the dataset
	Secret          []byte
	Root            string // lme-v1 root; Root/public and Root/private are populated
	Dataset         DatasetPin
	SegmentBytes    int
	AllowEmptyTurns bool // empty-turn policy omit-recorded; default is a hard error
	// Recover removes leftovers of an incomplete publication (entries present without a manifest).
	Recover bool
	// Plan, when set, binds the import to an exact sample plan: the items must be exactly the
	// pilot and dev ids, and the binding is recorded in the manifest.
	Plan *PlanInput
}

// PlanInput is a verified sample plan as ImportAll needs it.
type PlanInput struct {
	Binding  PlanBinding
	PilotIDs []string
	DevIDs   []string
}

// ImportAll imports every item or nothing: all cases are built in a staging directory under Root
// and moved into place only after every case passed its round-trip audit.
func ImportAll(ctx context.Context, o ImportOptions) error {
	if o.SegmentBytes == 0 {
		o.SegmentBytes = segment.DefaultSegmentBytes
	}
	if o.Plan != nil {
		if err := checkPlanInput(o.Plan, o.Items); err != nil {
			return err
		}
	}
	if len(o.Items) == 0 || len(o.Secret) < 16 || o.Root == "" {
		return errors.New("items, secret (>=16 bytes) and root are required")
	}
	unlock, err := lockRoot(o.Root)
	if err != nil {
		return err
	}
	defer unlock()
	pub, priv := filepath.Join(o.Root, PublicDir), filepath.Join(o.Root, PrivateDir)
	targets := []string{filepath.Join(pub, "cases"), filepath.Join(pub, QuestionsFile), filepath.Join(pub, ManifestFile), filepath.Join(priv, PrivateMapFile)}
	if has, err := present(targets[2]); err != nil {
		return fmt.Errorf("cannot determine whether an import is committed: %w", err)
	} else if has {
		return fmt.Errorf("%s already exists (committed import); refusing to overwrite", targets[2])
	}
	// Under the root lock no other writer exists, so a staging dir or entries without a manifest
	// are leftovers of an interrupted run.
	stage := filepath.Join(o.Root, ".staging-import")
	for _, t := range []string{stage, targets[0], targets[1], targets[3]} {
		has, err := present(t)
		if err != nil {
			return fmt.Errorf("cannot inspect %s: %w", t, err)
		}
		if has {
			if !o.Recover {
				return fmt.Errorf("%s exists without a manifest: incomplete earlier import; inspect and rerun with recovery", t)
			}
			if err := os.RemoveAll(t); err != nil {
				return err
			}
		}
	}
	if err := os.Mkdir(stage, 0o700); err != nil {
		return fmt.Errorf("staging: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(stage)
		}
	}()
	items := append([]RawItem(nil), o.Items...)
	sort.Slice(items, func(i, j int) bool { return items[i].QuestionID < items[j].QuestionID })
	var outs []*CaseOutput
	for i, it := range items {
		if i > 0 && items[i-1].QuestionID == it.QuestionID {
			return fmt.Errorf("duplicate question in import set")
		}
		id, err := CaseID(o.Secret, it.QuestionID)
		if err != nil {
			return err
		}
		out, err := BuildCase(ctx, o.Secret, it, filepath.Join(stage, PublicDir, "cases", id), o.SegmentBytes, o.AllowEmptyTurns)
		if err != nil {
			return err
		}
		outs = append(outs, out)
	}
	sort.Slice(outs, func(i, j int) bool { return outs[i].Binding.CaseID < outs[j].Binding.CaseID })

	var qbuf, pbuf bytes.Buffer
	m := Manifest{Schema: ManifestSchema, Dataset: o.Dataset, ImporterVersion: ImporterVersion,
		Params:   Params{SegmentBytes: o.SegmentBytes, OversizePolicy: segment.SpecVersion, OpaqueIDLen: OpaqueIDLen, EmptyTurnPolicy: policy(o.AllowEmptyTurns)},
		IDScheme: OpaqueIDScheme, IDSecretSHA256: artifact.SHA256Hex(o.Secret), TimeNormal: TimeNormalization,
		Segmentation: segment.SpecVersion, SegmentSpecSHA: segment.SpecSHA256(),
		Framing: Framing{ID: FramingID, SHA256: FramingSHA256()}}
	if o.Plan != nil {
		m.Sample = o.Plan.Binding
	}
	pb, err := artifact.Marshal(m.Params)
	if err != nil {
		return err
	}
	m.ParamsSHA256 = artifact.SHA256Hex(pb)
	for _, out := range outs {
		qb, err := artifact.Marshal(out.Question)
		if err != nil {
			return err
		}
		qbuf.Write(append(qb, '\n'))
		rb, err := artifact.Marshal(out.Private)
		if err != nil {
			return err
		}
		pbuf.Write(append(rb, '\n'))
		b := out.Binding
		m.Cases = append(m.Cases, b)
		m.SampleIDs = append(m.SampleIDs, b.CaseID)
		m.Artifacts = append(m.Artifacts, ArtifactHash{Path: b.SourcesPath, Kind: "sources", SHA256: b.SourcesSHA256},
			ArtifactHash{Path: b.ExportPath + "/" + artifact.ManifestName, Kind: "export", SHA256: b.ExportManifestSHA256})
	}
	if m.SampleSHA256, err = ListSHA256(m.SampleIDs); err != nil {
		return err
	}
	m.Artifacts = append(m.Artifacts, ArtifactHash{Path: QuestionsFile, Kind: "questions", SHA256: artifact.SHA256Hex(qbuf.Bytes())})
	mb, err := MarshalIndented(m)
	if err != nil {
		return err
	}
	if err := artifact.WriteFileSync(filepath.Join(stage, PublicDir, QuestionsFile), qbuf.Bytes()); err != nil {
		return err
	}
	if err := artifact.WriteFileSync(filepath.Join(stage, PublicDir, ManifestFile), mb); err != nil {
		return err
	}
	if err := artifact.WriteFileSync(filepath.Join(stage, PrivateDir, PrivateMapFile), pbuf.Bytes()); err != nil {
		return err
	}
	if err := publish(stage, pub, priv); err != nil {
		return err
	}
	ok = true
	return os.RemoveAll(stage)
}

// publishHook is called before every publication step; tests inject failures through it.
var publishHook = func(step string) error { return nil }

type pubStep struct {
	name, src, dst string
	dir            bool
}

// File-system seams; tests inject failures through them.
var (
	syncDir = func(d string) error {
		f, err := os.Open(d)
		if err != nil {
			return err
		}
		defer f.Close()
		return f.Sync()
	}
	removeFile = os.Remove
)

// ErrCommitUncertain is wrapped when the manifest marker may be visible while durability of the
// publication could not be confirmed. Data the marker points to is never deleted in that case.
var ErrCommitUncertain = errors.New("commit uncertain")

// lockRoot takes an exclusive, non-blocking lock on Root/.import.lock for the whole import,
// recovery included. A second invocation is refused as busy without touching anything.
func lockRoot(root string) (func(), error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(root, ".import.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another import or recovery holds %s (busy): %w", root, err)
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// place moves one staged entry to a destination that must not exist: files via hard link (fails
// if the destination appeared after preflight), directories via a rename onto a path that must
// not exist. It reports whether the effect became visible; syncing is separate.
func place(s pubStep) error {
	if s.dir {
		if has, err := present(s.dst); err != nil {
			return fmt.Errorf("cannot inspect %s: %w", s.dst, err)
		} else if has {
			return fmt.Errorf("%s appeared after preflight", s.dst)
		}
		return os.Rename(s.src, s.dst)
	}
	if err := os.Link(s.src, s.dst); err != nil {
		return err
	}
	os.Remove(s.src)
	return nil
}

func removeEntry(d pubStep) error {
	if d.dir {
		return os.RemoveAll(d.dst)
	}
	return removeFile(d.dst)
}

func rollback(done []pubStep) []error {
	var errs []error
	for k := len(done) - 1; k >= 0; k-- {
		if e := removeEntry(done[k]); e != nil {
			errs = append(errs, e)
		}
	}
	return errs
}

// publish makes the import visible in a fixed order: private map, cases, questions and, last, the
// public manifest, the commit marker. A step counts as published the moment its link/rename
// succeeded, before its directory sync. A failure before the marker rolls back every placed
// entry in reverse. A failure at the marker step removes the marker first; data is deleted only
// if that removal is confirmed durable, otherwise it is kept and the error says so. A marker
// that cannot be removed leaves a consistent committed tree and returns ErrCommitUncertain.
func publish(stage, pub, priv string) error {
	for _, d := range []string{pub, priv} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	steps := []pubStep{
		{"private-map", filepath.Join(stage, PrivateDir, PrivateMapFile), filepath.Join(priv, PrivateMapFile), false},
		{"cases", filepath.Join(stage, PublicDir, "cases"), filepath.Join(pub, "cases"), true},
		{"questions", filepath.Join(stage, PublicDir, QuestionsFile), filepath.Join(pub, QuestionsFile), false},
		{"manifest", filepath.Join(stage, PublicDir, ManifestFile), filepath.Join(pub, ManifestFile), false},
	}
	var done []pubStep
	fail := func(s pubStep, err error) error {
		if rerrs := rollback(done); len(rerrs) > 0 {
			return fmt.Errorf("publish %s: %w (rollback incomplete: %v; rerun with recovery)", s.name, err, rerrs)
		}
		return fmt.Errorf("publish %s: %w (rolled back)", s.name, err)
	}
	for _, s := range steps {
		if err := publishHook(s.name); err != nil {
			return fail(s, err)
		}
		if err := place(s); err != nil {
			return fail(s, err)
		}
		done = append(done, s) // visible from here on
		if err := syncDir(filepath.Dir(s.dst)); err != nil {
			if s.name != "manifest" {
				return fail(s, err)
			}
			// The marker is visible. Take it down before touching any data.
			if rmErr := removeEntry(s); rmErr != nil {
				return fmt.Errorf("publish manifest: %w: marker is visible, data kept, sync failed: %v (remove failed: %v)", ErrCommitUncertain, err, rmErr)
			}
			done = done[:len(done)-1]
			if syErr := syncDir(filepath.Dir(s.dst)); syErr != nil {
				return fmt.Errorf("publish manifest: %w: marker removed but removal not confirmed durable (%v); data kept, rerun with recovery", ErrCommitUncertain, syErr)
			}
			return fail(s, err)
		}
	}
	return nil
}

func policy(allow bool) string {
	if allow {
		return EmptyTurnOmit
	}
	return EmptyTurnError
}

func checkPlanInput(p *PlanInput, items []RawItem) error {
	want := map[string]bool{}
	for _, id := range append(append([]string{}, p.PilotIDs...), p.DevIDs...) {
		want[id] = true
	}
	if len(want) != len(p.PilotIDs)+len(p.DevIDs) || len(items) != len(want) {
		return errors.New("plan ids and import items differ in count")
	}
	for _, it := range items {
		if !want[it.QuestionID] {
			return errors.New("import item is not in the sample plan")
		}
	}
	ph, err := ListSHA256(p.PilotIDs)
	if err != nil {
		return err
	}
	dh, err := ListSHA256(p.DevIDs)
	if err != nil {
		return err
	}
	if ph != p.Binding.PilotSHA256 || dh != p.Binding.DevSHA256 || p.Binding.PlanSHA256 == "" {
		return errors.New("plan binding hashes do not match the pilot/dev ids")
	}
	return nil
}

// present reports whether path exists. Only os.ErrNotExist means absent; every other error
// (permissions, not a directory, I/O) is returned so callers fail closed before any cleanup.
func present(path string) (bool, error) {
	_, err := os.Lstat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	}
	return false, err
}
