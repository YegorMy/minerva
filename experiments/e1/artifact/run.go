package artifact

import (
	"os"
	"path/filepath"
	"reflect"
)

// RunSchema is the run descriptor format.
const (
	RunSchema = "e1-run/1"
	RunName   = "RUN.json"
)

// ScheduleEntry lists the replicates of one (segment, arm).
type ScheduleEntry struct {
	SegmentID    string   `json:"segment_id"`
	Arm          string   `json:"arm"`
	ReplicateIDs []string `json:"replicate_ids"`
}

// RunFile is the immutable RUN.json.
type RunFile struct {
	FinancialProtocol    string          `json:"financial_protocol,omitempty"`
	Schema               string          `json:"schema"`
	RunID                string          `json:"run_id"`
	FreezeSHA256         string          `json:"freeze_sha256"`
	ExportManifestSHA256 string          `json:"export_manifest_sha256"`
	Schedule             []ScheduleEntry `json:"schedule"`
}

// Validate checks shape: unique (segment, arm), non-empty unique replicate ids.
func (r RunFile) Validate() error {
	if r.Schema != RunSchema || r.RunID == "" || !IsSHA256(r.FreezeSHA256) || !IsSHA256(r.ExportManifestSHA256) || len(r.Schedule) == 0 {
		return formatErr("bad run descriptor")
	}
	seen := map[[2]string]bool{}
	for _, e := range r.Schedule {
		k := [2]string{e.SegmentID, e.Arm}
		if e.SegmentID == "" || (e.Arm != "A" && e.Arm != "B") || seen[k] || len(e.ReplicateIDs) == 0 {
			return formatErr("bad or duplicate schedule entry")
		}
		seen[k] = true
		rs := map[string]bool{}
		for _, id := range e.ReplicateIDs {
			if id == "" || rs[id] {
				return formatErr("bad or duplicate replicate id")
			}
			rs[id] = true
		}
	}
	return nil
}

// WriteRun creates RUN.json exclusively and fsyncs it.
func WriteRun(runDir string, r RunFile) error {
	if err := r.Validate(); err != nil {
		return err
	}
	b, err := Marshal(r)
	if err != nil {
		return err
	}
	return WriteFileSync(filepath.Join(runDir, RunName), b)
}

// ReadRun reads RUN.json strictly. A missing file returns an error satisfying os.IsNotExist
// via errors.Is(err, os.ErrNotExist).
func ReadRun(runDir string) (RunFile, error) {
	var r RunFile
	b, err := ReadInside(runDir, RunName, 64<<20)
	if err != nil {
		return r, err
	}
	if err := DecodeStrict(b, &r); err != nil {
		return RunFile{}, err
	}
	return r, r.Validate()
}

// RunExists reports whether RUN.json exists in runDir.
func RunExists(runDir string) bool {
	_, err := os.Lstat(filepath.Join(runDir, RunName))
	return err == nil
}

// Matches reports an error unless got equals want in every field (schedule order matters
// not: entries are compared as sets keyed by segment and arm).
func (r RunFile) Matches(want RunFile) error {
	if r.FinancialProtocol != want.FinancialProtocol || r.RunID != want.RunID || r.FreezeSHA256 != want.FreezeSHA256 || r.ExportManifestSHA256 != want.ExportManifestSHA256 {
		return formatErr("run descriptor differs from the directory (run_id, freeze or export)")
	}
	idx := func(s []ScheduleEntry) map[[2]string][]string {
		m := map[[2]string][]string{}
		for _, e := range s {
			m[[2]string{e.SegmentID, e.Arm}] = e.ReplicateIDs
		}
		return m
	}
	if !reflect.DeepEqual(idx(r.Schedule), idx(want.Schedule)) {
		return formatErr("run schedule differs from the directory")
	}
	return nil
}
