package longmemeval

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/e1/segment"
)

// ImporterVersion identifies this importer in the manifest.
const ImporterVersion = "lme-importer/1"

// Pinned dataset (RFC-013, SOURCE.txt / EXPECTED.sha256).
var PinnedDataset = DatasetPin{Repo: "xiaowu0162/longmemeval-cleaned", Revision: "98d7416c24c778c2fee6e6f3006e7a073259d48f",
	File: DatasetFile, SHA256: "d6f21ea9d60a0d56f34a05b609c79c88a451d2ae03597821ea3d5a9678c3a442"}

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
}

// ImportAll imports every item or nothing: all cases are built in a staging directory under Root
// and moved into place only after every case passed its round-trip audit.
func ImportAll(ctx context.Context, o ImportOptions) error {
	if o.SegmentBytes == 0 {
		o.SegmentBytes = segment.DefaultSegmentBytes
	}
	if len(o.Items) == 0 || len(o.Secret) < 16 || o.Root == "" {
		return errors.New("items, secret (>=16 bytes) and root are required")
	}
	pub, priv := filepath.Join(o.Root, PublicDir), filepath.Join(o.Root, PrivateDir)
	targets := []string{filepath.Join(pub, "cases"), filepath.Join(pub, QuestionsFile), filepath.Join(pub, ManifestFile), filepath.Join(priv, PrivateMapFile)}
	for _, t := range targets {
		if _, err := os.Lstat(t); err == nil {
			return fmt.Errorf("%s already exists; refusing to overwrite", t)
		}
	}
	stage := filepath.Join(o.Root, ".staging-import")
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
	// Move into place (all targets were checked absent).
	moves := [][2]string{
		{filepath.Join(stage, PublicDir, "cases"), targets[0]},
		{filepath.Join(stage, PublicDir, QuestionsFile), targets[1]},
		{filepath.Join(stage, PublicDir, ManifestFile), targets[2]},
		{filepath.Join(stage, PrivateDir, PrivateMapFile), targets[3]},
	}
	for _, d := range []string{pub, priv} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	for _, mv := range moves {
		if err := os.Rename(mv[0], mv[1]); err != nil {
			return err
		}
	}
	ok = true
	return os.RemoveAll(stage)
}

func policy(allow bool) string {
	if allow {
		return EmptyTurnOmit
	}
	return EmptyTurnError
}
