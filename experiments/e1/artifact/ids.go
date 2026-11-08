package artifact

import (
	"sort"
)

// Domain tags of composite IDs.
const (
	TaskIDDomain = "e1-task/1"
	UnitIDDomain = "e1-unit/1"
)

// TaskIDParts are the inputs of a task ID.
type TaskIDParts struct {
	RunID                string
	FreezeSHA256         string
	SnapshotID           string
	SourceSnapshotSHA256 string
	Arm                  string
	SegmentID            string
	ReplicateID          string
	WireInputSHA256      string
	PromptSHA256         string
	SchemaSHA256         string
	InputFormatSHA256    string
}

// TaskID = sha256(["e1-task/1", run_id, freeze_sha256, snapshot_id, source_snapshot_sha256,
// arm, segment_id, replicate_id, wire_input_sha256, prompt_sha256, schema_sha256,
// input_format_sha256]) over compact UTF-8 JSON.
func TaskID(p TaskIDParts) (string, error) {
	return HashArray(TaskIDDomain, p.RunID, p.FreezeSHA256, p.SnapshotID, p.SourceSnapshotSHA256,
		p.Arm, p.SegmentID, p.ReplicateID, p.WireInputSHA256, p.PromptSHA256, p.SchemaSHA256, p.InputFormatSHA256)
}

// UnitID = sha256(["e1-unit/1", task_id, record_index]).
func UnitID(taskID string, recordIndex int) (string, error) {
	return HashArray(UnitIDDomain, taskID, recordIndex)
}

// SourceTuple declares one source part by content.
type SourceTuple struct {
	EventID             string
	Revision            int64
	PartIndex           int
	CanonicalTextSHA256 string
}

// SourceSnapshotSHA256 hashes the compact JSON array, sorted by (event_id, revision, part),
// of [event_id, revision, part, canonical_text_sha256] over the distinct selected tuples.
// Identical duplicates collapse; two tuples with the same key but different content are an
// error.
func SourceSnapshotSHA256(tuples []SourceTuple) (string, error) {
	ts := append([]SourceTuple(nil), tuples...)
	sort.Slice(ts, func(i, j int) bool {
		a, b := ts[i], ts[j]
		if a.EventID != b.EventID {
			return a.EventID < b.EventID
		}
		if a.Revision != b.Revision {
			return a.Revision < b.Revision
		}
		return a.PartIndex < b.PartIndex
	})
	arr := make([]any, 0, len(ts))
	for i, t := range ts {
		if i > 0 {
			p := ts[i-1]
			if p.EventID == t.EventID && p.Revision == t.Revision && p.PartIndex == t.PartIndex {
				if p.CanonicalTextSHA256 != t.CanonicalTextSHA256 {
					return "", formatErr("conflicting source tuple content")
				}
				continue
			}
		}
		arr = append(arr, []any{t.EventID, t.Revision, t.PartIndex, t.CanonicalTextSHA256})
	}
	b, err := Marshal(arr)
	if err != nil {
		return "", err
	}
	return SHA256Hex(b), nil
}
