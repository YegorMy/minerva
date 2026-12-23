// Package source is the public contract implemented by history adapters.
// Adapters read immutable snapshots and emit records; they never own persistence.
package source

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/YegorMy/minerva/model"
)

const MaxRecordBytes = 16 << 20

type File struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// JSONLPosition is the parser state immediately after a complete segment.
type JSONLPosition struct {
	Line  int             `json:"line"`
	State json.RawMessage `json:"state"`
}

type JSONLParser interface {
	ValidJSONLPosition(JSONLPosition) bool
}

type JSONLStream interface {
	Stream
	JSONLPosition() (JSONLPosition, error)
}

type Snapshot struct {
	JSONL       *JSONLPosition `json:"-"` // continuation for the one retained logical file
	ByteStart   int64          `json:"-"`
	Root        string         `json:"-"`
	Files       []File         `json:"files"`
	Fingerprint string         `json:"fingerprint"`
	Warnings    []Diagnostic   `json:"warnings,omitempty"`
}

// JSONLLocator identifies both the source line and, for a segment, the
// artifact byte offset in the source and physical line inside the artifact.
func (s Snapshot) JSONLLocator(line int) string {
	if s.ByteStart > 0 {
		return fmt.Sprintf("line:%d#segment:%d:%d", line, s.ByteStart, line-s.JSONL.Line)
	}
	return fmt.Sprintf("line:%d", line)
}

func (s Snapshot) Path(f File) (string, error) {
	if !filepath.IsLocal(f.Path) {
		return "", fmt.Errorf("unsafe snapshot path: %q", f.Path)
	}
	return filepath.Join(s.Root, f.Path), nil
}

type Diagnostic struct {
	Code    string `json:"code"`
	File    string `json:"file,omitempty"`
	Line    int    `json:"line,omitempty"`
	Message string `json:"message"` // Never include transcript content or secrets.
}

// Informational reports whether a diagnostic code only describes the source. An
// import does not count such diagnostics as warnings.
func Informational(code string) bool {
	return code == "schema_supported" || code == "metadata_optional"
}

type Manifest struct {
	TextCoverage *model.TextCoverage `json:"text_coverage,omitempty"`
	Adapter      string              `json:"adapter"`
	Version      string              `json:"version"`
	Files        int                 `json:"files"`
	Warnings     []Diagnostic        `json:"warnings,omitempty"`
}

type Checkpoint struct {
	Snapshot string `json:"snapshot"`
	Position int64  `json:"position"`
}

type Conversation struct {
	Key       string
	Title     string
	ParentKey string
	// ActiveLeafKey is the provider's selected leaf event key of a branching
	// conversation (ChatGPT current_node); "" when unknown or not branching.
	ActiveLeafKey string
	// Workspace is the session working directory for agent transcripts; nil when unknown.
	Workspace *model.Workspace
}

type Event struct {
	Key             string
	ConversationKey string
	ParentKey       string
	Ordinal         int64
	Role            string
	Kind            string
	OccurredAt      *time.Time
	SourceTime      *model.SourceTime
	Parts           []model.Part
	Author          *model.Author
	Raw             json.RawMessage
}

// Exactly one of Conversation, Event, or Warning must be set.
// File is a relative snapshot path; Locator identifies a line or provider row.
type Record struct {
	Conversation *Conversation
	Event        *Event
	Warning      *Diagnostic
	File         string
	Locator      string
}

type Adapter interface {
	ID() string
	Inspect(context.Context, Snapshot) (Manifest, error)
	Open(context.Context, Snapshot, Checkpoint) (Stream, error)
}

// Inspect retains capture-level coverage warnings independently of the adapter.
func Inspect(ctx context.Context, adapter Adapter, snapshot Snapshot) (Manifest, error) {
	if adapter == nil {
		return Manifest{}, fmt.Errorf("source adapter is required")
	}
	ReportProgress(ctx, Progress{Phase: Inspecting})
	manifest, err := adapter.Inspect(ctx, snapshot)
	warnings := make([]Diagnostic, 0, len(snapshot.Warnings)+len(manifest.Warnings))
	warnings = append(warnings, snapshot.Warnings...)
	manifest.Warnings = append(warnings, manifest.Warnings...)
	return manifest, err
}

type Stream interface {
	Next(context.Context) (Record, error) // io.EOF signals completion.
	Checkpoint() Checkpoint
	Close() error
}

type SliceStream struct {
	Records     []Record
	Position    int
	Fingerprint string
}

func (s *SliceStream) Next(ctx context.Context) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	if s.Position >= len(s.Records) {
		return Record{}, io.EOF
	}
	r := s.Records[s.Position]
	s.Position++
	return r, nil
}
func (s *SliceStream) Checkpoint() Checkpoint {
	return Checkpoint{Snapshot: s.Fingerprint, Position: int64(s.Position)}
}
func (s *SliceStream) Close() error { return nil }

// RecordTime is the instant source time of a timestamp parsed from the source record; nil stays nil.
func RecordTime(at *time.Time) *model.SourceTime {
	if at == nil {
		return nil
	}
	return model.InstantSourceTime(*at, "source_record")
}
