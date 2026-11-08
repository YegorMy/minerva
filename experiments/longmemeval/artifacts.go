package longmemeval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// Schema identifiers and fixed vocabulary of the importer outputs.
const (
	ManifestSchema   = "lme-benchmark/1"
	SourcesSchema    = "lme-sources/1"
	QuestionsSchema  = "lme-questions/1"
	PrivateMapSchema = "lme-private/1"
	AuditSchema      = "lme-audit/1"
	SamplePlanSchema = "lme-sample/1"
	// TimeNormalization names the documented date normalization (DESIGN.md section 4).
	TimeNormalization = "lme-time/1"
	// OpaqueIDScheme names the HMAC-based opaque id construction (DESIGN.md section 3).
	OpaqueIDScheme = "lme-id/1"

	PrecisionMinute  = "minute"
	TimeBasisSession = "session"
	TimeBasisQuery   = "query"

	// Representations of a memory row key (case, representation, extractor profile, replicate).
	ReprRaw         = "raw"
	ReprExtractionA = "extraction-a"
	ReprExtractionB = "extraction-b"

	PilotAnswerable = 44
	PilotAbstention = 6
	DevQuestions    = 3
)

// ---- model-visible: sources ----

// SessionTime is the only time the dataset provides for a session. There is no per-turn time:
// every turn of the session inherits it with Basis "session", and order is carried by ordinals.
type SessionTime struct {
	Original  string `json:"original"`  // e.g. "2023/05/20 (Sat) 02:21", byte-exact
	Normal    string `json:"normal"`    // RFC 3339; "Z" is a floating wall clock, no timezone guessed
	Precision string `json:"precision"` // PrecisionMinute
	Basis     string `json:"basis"`     // TimeBasisSession or TimeBasisQuery
}

// SourceTurn is one message of a session. Content is the original string, byte for byte.
type SourceTurn struct {
	Ordinal int    `json:"turn_ordinal"` // 0-based position in the session
	Role    string `json:"role"`
	Content string `json:"content"`
}

// SourceSession is one conversation of a namespace. ID is opaque and namespace-scoped.
type SourceSession struct {
	ID      string       `json:"session_id"`
	Ordinal int          `json:"session_ordinal"` // 0-based position in haystack_sessions
	Time    SessionTime  `json:"time"`
	Turns   []SourceTurn `json:"turns"`
}

// SourceNamespace is the Sources/export description of one question instance: all of its haystack
// sessions and nothing else. It carries no question, type, answer, evidence flag or original ID.
type SourceNamespace struct {
	Schema      string          `json:"schema"` // SourcesSchema
	NamespaceID string          `json:"namespace_id"`
	Sessions    []SourceSession `json:"sessions"`
}

// ---- model-visible after ingestion: questions ----

// QuestionRow is one line of questions.jsonl. QuestionDate is query-now for the answerer and for
// time-aware retrieval; it never appears in sources.
type QuestionRow struct {
	Schema       string      `json:"schema"` // QuestionsSchema
	CaseID       string      `json:"case_id"`
	ContextIDs   []string    `json:"context_ids"` // opaque context ids of the case's namespace
	Question     string      `json:"question"`
	QuestionDate SessionTime `json:"question_date"` // Basis is "query"
}

// ---- evaluator-only: private map ----

// PrivateRow is one line of private-map.jsonl. It is the only place original identifiers, labels,
// gold answers and evidence flags exist.
type PrivateRow struct {
	Schema           string           `json:"schema"` // PrivateMapSchema
	CaseID           string           `json:"case_id"`
	OriginalID       string           `json:"original_question_id"`
	QuestionType     string           `json:"question_type"`
	Abstention       bool             `json:"abstention"`
	Answer           json.RawMessage  `json:"answer"` // typed original JSON scalar
	AnswerSessionIDs []string         `json:"answer_session_ids"`
	Sessions         []PrivateSession `json:"sessions"` // reverse map, in haystack order
}

// PrivateSession maps an opaque session id back to its original id and evidence turns.
type PrivateSession struct {
	OpaqueID   string `json:"opaque_session_id"`
	OriginalID string `json:"original_session_id"`
	Ordinal    int    `json:"session_ordinal"`
	IsAnswer   bool   `json:"is_answer_session"`
	// ContextID is the e1-export context (Minerva conversation) id of this session.
	ContextID string `json:"context_id"`
	// Turns maps every turn ordinal to its canonical event/part, so recall at session and turn
	// level needs neither the secret nor re-derivation.
	Turns []TurnRef `json:"turns"`
}

// TurnRef is the reverse reference of one turn: ordinal -> canonical event and part. EventID is
// the Minerva event id, Revision and PartIndex address the part (always revision 1, part 0 for
// a one-part text turn; stored explicitly, not assumed). HasAnswer is the dataset flag.
type TurnRef struct {
	Ordinal   int    `json:"turn_ordinal"`
	EventID   string `json:"event_id"`
	Revision  int64  `json:"revision"`
	PartIndex int    `json:"part_index"`
	HasAnswer bool   `json:"has_answer"`
	// OmittedEmpty marks a source turn with empty content: kept in sources.json, absent from the
	// store and the export (EventID empty, Revision 0).
	OmittedEmpty bool `json:"omitted_empty,omitempty"`
}

// Empty-turn policies (Params.EmptyTurnPolicy).
const (
	EmptyTurnError = "error"
	EmptyTurnOmit  = "omit-recorded" // sources keep the turn; store/export omit it; counted in the binding
)

// ---- manifest ----

// DatasetPin pins the exact dataset bytes.
type DatasetPin struct {
	Repo     string `json:"repo"`     // e.g. xiaowu0162/longmemeval-cleaned
	Revision string `json:"revision"` // full commit hash, never "main"
	File     string `json:"file"`     // DatasetFile
	SHA256   string `json:"sha256"`   // of the raw file bytes
}

// Params are the importer parameters that influence output bytes.
type Params struct {
	SegmentBytes    int    `json:"segment_bytes"`
	OversizePolicy  string `json:"oversize_policy"` // "error" or "segmentation/1"
	OpaqueIDLen     int    `json:"opaque_id_hex_len"`
	EmptyTurnPolicy string `json:"empty_turn_policy"`
}

// ArtifactHash lists one output file of the import with its digest.
type ArtifactHash struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"` // "sources" | "export" | "questions" | "audit"
	SHA256 string `json:"sha256"`
}

// Manifest is lme-benchmark/1: the immutable record binding an import to its inputs. It holds no
// question text, labels or gold.
type Manifest struct {
	Schema          string         `json:"schema"` // ManifestSchema
	Dataset         DatasetPin     `json:"dataset"`
	ImporterVersion string         `json:"importer_version"`
	Params          Params         `json:"params"`
	ParamsSHA256    string         `json:"params_sha256"`    // hash of canonical Params
	IDScheme        string         `json:"id_scheme"`        // OpaqueIDScheme
	IDSecretSHA256  string         `json:"id_secret_sha256"` // hash of the per-import secret, never the secret
	TimeNormal      string         `json:"time_normalization"`
	Segmentation    string         `json:"segmentation"` // segment.SpecVersion
	SegmentSpecSHA  string         `json:"segmentation_spec_sha256"`
	Framing         Framing        `json:"framing"`
	Sample          PlanBinding    `json:"sample_plan"` // exact plan this generation was imported for
	Cases           []CaseBinding  `json:"cases"`
	SampleIDs       []string       `json:"sample_case_ids"` // opaque case ids imported
	SampleSHA256    string         `json:"sample_sha256"`   // hash of the sorted sample list
	Artifacts       []ArtifactHash `json:"artifacts"`
}

// ---- audit ----

// Audit is the no-model audit report. Counts only, no content. TypeCounts, AbstentionCount and
// AnswerTypes are evaluator-side and are written only to the private audit file.
type Audit struct {
	Schema                   string         `json:"schema"` // AuditSchema
	DatasetSHA256            string         `json:"dataset_sha256"`
	Questions                int            `json:"questions"`
	UniqueQuestionIDs        int            `json:"unique_question_ids"`
	LengthMismatches         int            `json:"haystack_length_mismatches"`
	Roles                    map[string]int `json:"roles"`
	UnparsedDates            int            `json:"unparsed_dates"`
	WeekdayMismatches        int            `json:"weekday_mismatches"`
	UnorderedHaystacks       int            `json:"haystacks_not_sorted_by_date"`
	SessionsMoved            int            `json:"sessions_moved_by_time_sort"` // sessions whose position changes under the stable time sort
	AnswerSessionsMissing    int            `json:"answer_session_ids_not_in_haystack,omitempty"`
	HasAnswerTurns           int            `json:"has_answer_turns,omitempty"`
	ReplacementChars         int            `json:"turns_with_u_fffd"`
	ErrorCount               int            `json:"error_count"`
	SessionsAfterQuestion    int            `json:"sessions_after_question_date"`
	Sessions                 int            `json:"sessions"`
	Turns                    int            `json:"turns"`
	UTF8Bytes                int64          `json:"utf8_bytes"`
	MaxSessionBytes          int64          `json:"max_session_bytes"`
	MaxTurnBytes             int64          `json:"max_turn_bytes"`
	MinSessionsPerQ          int            `json:"min_sessions_per_question"`
	MaxSessionsPerQ          int            `json:"max_sessions_per_question"`
	EmptySessions            int            `json:"empty_sessions"`
	EmptyTurns               int            `json:"empty_turns"`
	InvalidUTF8Turns         int            `json:"invalid_utf8_turns"`
	OversizedTurns           int            `json:"turns_over_segment_limit"`
	DuplicateIDsInQ          int            `json:"duplicate_session_ids_within_question"`
	SessionOccurrences       int            `json:"session_id_occurrences"`
	UniqueSessionIDs         int            `json:"unique_session_ids"`
	UniqueSessionBodies      int            `json:"unique_session_bodies"`       // roles+content only
	UniqueSessionDatedBodies int            `json:"unique_session_dated_bodies"` // date+roles+content, no id
	UniqueSessionContents    int            `json:"unique_session_contents"`     // exact input bytes; reuse potential only
	TypeCounts               map[string]int `json:"type_counts,omitempty"`       // private audit only
	AbstentionCount          int            `json:"abstention_count,omitempty"`  // private audit only
	AnswerTypes              map[string]int `json:"answer_json_types,omitempty"` // private audit only
	Errors                   []string       `json:"errors,omitempty"`            // non-empty means no export
}

// ---- sample plan ----

// SamplePlan fixes the pilot and dev selections before any model run. Strata exist only on the
// private side; model-visible artifacts see opaque case ids.
type SamplePlan struct {
	Schema        string         `json:"schema"` // SamplePlanSchema
	DatasetSHA256 string         `json:"dataset_sha256"`
	Seed          string         `json:"seed"`
	MethodSHA256  string         `json:"method_sha256"`      // hash of the selection spec text
	StratumPop    map[string]int `json:"stratum_population"` // answerable per type + "abstention"
	StratumTarget map[string]int `json:"stratum_target"`
	PilotIDs      []string       `json:"pilot_original_ids"` // private
	DevIDs        []string       `json:"dev_original_ids"`   // private, disjoint from pilot
	PilotSHA256   string         `json:"pilot_sha256"`
	DevSHA256     string         `json:"dev_sha256"`
}

// Validate is a stub that checks sizes and pilot/dev disjointness.
func (p SamplePlan) Validate() error { return validatePlan(p) }

// ---- case binding and framing ----

// Fixed Minerva identity inputs of every case. Minerva ids are sha256 over (space, provider,
// origin, key), so with these constants and opaque keys every id is reproducible from public
// bindings alone.
const (
	Provider       = "chatgpt"
	Origin         = "lme"
	SnapshotPrefix = "lme-snapshot/1:" // snapshot id = prefix + case id
)

// SessionKey is the conversation key given to Minerva for a session: the opaque session id.
// TurnKey is the message (event) key of turn ordinal i inside a conversation: "m%04d".
// Neither depends on the secret, a temp path or the output path.

// ContextBinding ties one session (opaque id) to its e1-export context id.
type ContextBinding struct {
	SessionID      string `json:"session_id"`      // opaque; also the Minerva conversation key
	SessionOrdinal int    `json:"session_ordinal"` // position in the original haystack
	ContextID      string `json:"context_id"`      // app.ConversationID(space, Provider, Origin, SessionID)
}

// CaseBinding is the typed link case_id -> namespace_id -> sources/export path and hash ->
// ordered context ids. Paths are relative to the public root. Contexts are in import order
// (session time, then haystack ordinal) and QuestionRow.ContextIDs repeats exactly this list.
type CaseBinding struct {
	CaseID               string           `json:"case_id"`
	NamespaceID          string           `json:"namespace_id"` // also the Minerva space id
	SnapshotID           string           `json:"snapshot_id"`
	SourcesPath          string           `json:"sources_path"`
	SourcesSHA256        string           `json:"sources_sha256"`
	ExportPath           string           `json:"export_path"`
	ExportManifestSHA256 string           `json:"export_manifest_sha256"`
	SourceSnapshotSHA256 string           `json:"source_snapshot_sha256"`
	Segments             int              `json:"segments"`
	OmittedEmptyTurns    int              `json:"omitted_empty_turns"`
	Contexts             []ContextBinding `json:"contexts"`
}

// Framing pins the lme-framing/1 text. The e1 export format and frozen prompts cannot carry it,
// so a future LME request wrapper must deliver exactly this text to the extractor and to the
// answerer. It is metadata of the LME manifest, not a field of e1-export/1.
type Framing struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
}

// FramingID names the framing text.
const FramingID = "lme-framing/1"

// FramingText is the canonical lme-framing/1 text. Changing a byte changes FramingSHA256.
const FramingText = `lme-framing/1
Timestamps are floating wall-clock times of the form YYYY-MM-DDTHH:MM:00Z. The trailing Z is only a carrier: the real timezone is unknown and the value must not be read as UTC.
A timestamp belongs to a whole conversation session and has minute precision. Turns have no time of their own; every turn of a session carries the session timestamp.
The order of turns inside a session is the order of the events (turn ordinal). Sessions are ordered by timestamp, ties by their original order.
A relative date inside a session ("yesterday", "last week") is relative to that session's timestamp.
The question date, when given, is the current time of the question in the same floating wall-clock form.
`

// FramingSHA256 is the hash of FramingText.
func FramingSHA256() string {
	h := sha256.Sum256([]byte(FramingText))
	return hex.EncodeToString(h[:])
}

// PlanBinding ties an import generation to the exact sample plan file and its pilot/dev
// partition (hashes of original id lists; no labels).
type PlanBinding struct {
	PlanSHA256   string `json:"plan_file_sha256"`
	Seed         string `json:"seed"`
	MethodSHA256 string `json:"method_sha256"`
	PilotSHA256  string `json:"pilot_sha256"`
	DevSHA256    string `json:"dev_sha256"`
}
