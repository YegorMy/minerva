package minervaexport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/segment"
)

// DiagnosticsName is the sidecar file written next to the export manifest.
const DiagnosticsName = "source-diagnostics.json"

// DiagnosticsSchema identifies the sidecar format.
const DiagnosticsSchema = "e1-source-diagnostics/1"

// Sidecar is source-diagnostics.json: counts only, never text.
type Sidecar struct {
	Schema        string         `json:"schema"`
	Segmentation  string         `json:"segmentation"`
	SpecSHA256    string         `json:"segmentation_spec_sha256"`
	SegmentBytes  int            `json:"segment_bytes"`
	SnapshotID    string         `json:"snapshot_id"`
	Contexts      []Diagnostics  `json:"contexts"`
	SkippedByCode map[string]int `json:"skipped_contexts_by_status"`
}

// Options of Export.
type Options struct {
	DataDir       string
	Conversations []string
	OutDir        string
	SnapshotID    string
	SegmentBytes  int
	InputFormat   artifact.InputFormat
}

// Summary is the printable outcome (counts and hashes).
type Summary struct {
	Contexts             int            `json:"contexts"`
	Segments             int            `json:"segments"`
	SlicedParts          int            `json:"sliced_parts"`
	Skipped              map[string]int `json:"skipped_contexts_by_status"`
	SourceSnapshotSHA256 string         `json:"source_snapshot_sha256"`
	ManifestSHA256       string         `json:"export_manifest_sha256"`
	DiagnosticsSHA256    string         `json:"source_diagnostics_sha256"`
	SegmentationSpecSHA  string         `json:"segmentation_spec_sha256"`
}

// Export reads the listed conversations and writes an e1-real export plus the sidecar.
// Contexts without visible text are recorded in the sidecar with an explicit status and are
// not exported. Any other failure (unreadable conversation, a rune that cannot fit) aborts
// before anything is written.
func Export(ctx context.Context, o Options) (Summary, error) {
	var sum Summary
	if o.SegmentBytes == 0 {
		o.SegmentBytes = segment.DefaultSegmentBytes
	}
	if o.OutDir == "" || o.SnapshotID == "" || len(o.Conversations) == 0 {
		return sum, errors.New("out dir, snapshot id and at least one conversation are required")
	}
	seen := map[string]bool{}
	for _, id := range o.Conversations {
		if id == "" || seen[id] {
			return sum, errors.New("conversation list has an empty or repeated id")
		}
		seen[id] = true
	}
	if ents, err := os.ReadDir(o.OutDir); err == nil && len(ents) > 0 {
		return sum, fmt.Errorf("output directory %s is not empty", o.OutDir)
	}
	if info, err := os.Stat(o.DataDir); err != nil || !info.IsDir() {
		return sum, errors.New("data directory does not exist")
	}
	rd, err := OpenReader(ctx, o.DataDir)
	if err != nil {
		return sum, err
	}
	defer rd.Close()
	sc := Sidecar{Schema: DiagnosticsSchema, Segmentation: segment.SpecVersion, SpecSHA256: segment.SpecSHA256(),
		SegmentBytes: o.SegmentBytes, SnapshotID: o.SnapshotID, SkippedByCode: map[string]int{}}
	build := artifact.ExportBuild{Suite: artifact.SuiteReal, SnapshotID: o.SnapshotID, InputFormat: o.InputFormat}
	for _, id := range o.Conversations {
		parts, d, err := rd.ReadContext(ctx, id)
		if err != nil {
			return sum, err
		}
		if d.Status != StatusOK {
			sc.SkippedByCode[d.Status]++
			sc.Contexts = append(sc.Contexts, d)
			continue
		}
		res, err := segment.Build(id, parts, o.SegmentBytes)
		if err != nil {
			return sum, fmt.Errorf("conversation %s: %w", id, err)
		}
		if res.Status != segment.StatusOK || len(res.Segments) == 0 {
			return sum, fmt.Errorf("conversation %s: no segments for a context with visible parts", id)
		}
		cb := artifact.ContextBuild{ContextID: id, FamilyID: id}
		sliced := map[int]bool{}
		for _, s := range res.Segments {
			cb.Segments = append(cb.Segments, s.Build(parts))
			for _, e := range s.Events {
				if e.Sliced {
					d.Slices++
					sliced[e.PartPos] = true
				}
			}
		}
		d.Segments, d.SlicedParts = len(res.Segments), len(sliced)
		sum.Segments += d.Segments
		sum.SlicedParts += d.SlicedParts
		build.Contexts = append(build.Contexts, cb)
		sc.Contexts = append(sc.Contexts, d)
	}
	if len(build.Contexts) == 0 {
		return sum, errors.New("no listed conversation has visible text; nothing to export")
	}
	m, err := artifact.WriteExport(o.OutDir, build)
	if err != nil {
		return sum, err
	}
	raw, err := artifact.Marshal(sc)
	if err != nil {
		return sum, err
	}
	if err := artifact.WriteFileSync(filepath.Join(o.OutDir, DiagnosticsName), raw); err != nil {
		return sum, err
	}
	if _, err := artifact.ReadExport(o.OutDir); err != nil {
		return sum, fmt.Errorf("written export does not verify: %w", err)
	}
	mraw, err := artifact.ReadFileLimited(filepath.Join(o.OutDir, artifact.ManifestName), 64<<20)
	if err != nil {
		return sum, err
	}
	sum.Contexts, sum.Skipped = len(m.Contexts), sc.SkippedByCode
	sum.SourceSnapshotSHA256, sum.ManifestSHA256 = m.SourceSnapshotSHA256, artifact.SHA256Hex(mraw)
	sum.DiagnosticsSHA256, sum.SegmentationSpecSHA = artifact.SHA256Hex(raw), segment.SpecSHA256()
	return sum, nil
}
