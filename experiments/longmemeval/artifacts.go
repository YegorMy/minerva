package longmemeval

import "encoding/json"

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
	OpaqueID      string `json:"opaque_session_id"`
	OriginalID    string `json:"original_session_id"`
	Ordinal       int    `json:"session_ordinal"`
	HasAnswerTurn []int  `json:"has_answer_turns,omitempty"` // turn ordinals flagged has_answer
	IsAnswer      bool   `json:"is_answer_session"`
}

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
	SegmentBytes   int    `json:"segment_bytes"`
	OversizePolicy string `json:"oversize_policy"` // "error" or "segmentation/1"
	OpaqueIDLen    int    `json:"opaque_id_hex_len"`
}

// ArtifactHash lists one output file of the import with its digest.
type ArtifactHash struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"` // "export" | "questions" | "private" | "audit"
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
	SampleIDs       []string       `json:"sample_case_ids"` // opaque case ids imported
	SampleSHA256    string         `json:"sample_sha256"`   // hash of the sorted sample list
	Artifacts       []ArtifactHash `json:"artifacts"`
}

// ---- audit ----

// Audit is the no-model audit report. Counts only, no content. TypeCounts, AbstentionCount and
// AnswerTypes are evaluator-side and are written only to the private audit file.
type Audit struct {
	Schema                string         `json:"schema"` // AuditSchema
	DatasetSHA256         string         `json:"dataset_sha256"`
	Questions             int            `json:"questions"`
	UniqueQuestionIDs     int            `json:"unique_question_ids"`
	LengthMismatches      int            `json:"haystack_length_mismatches"`
	Roles                 map[string]int `json:"roles"`
	UnparsedDates         int            `json:"unparsed_dates"`
	WeekdayMismatches     int            `json:"weekday_mismatches"`
	UnorderedHaystacks    int            `json:"haystacks_not_sorted_by_date"`
	SessionsAfterQuestion int            `json:"sessions_after_question_date"`
	Sessions              int            `json:"sessions"`
	Turns                 int            `json:"turns"`
	UTF8Bytes             int64          `json:"utf8_bytes"`
	MaxSessionBytes       int64          `json:"max_session_bytes"`
	MaxTurnBytes          int64          `json:"max_turn_bytes"`
	MinSessionsPerQ       int            `json:"min_sessions_per_question"`
	MaxSessionsPerQ       int            `json:"max_sessions_per_question"`
	EmptySessions         int            `json:"empty_sessions"`
	EmptyTurns            int            `json:"empty_turns"`
	InvalidUTF8Turns      int            `json:"invalid_utf8_turns"`
	OversizedTurns        int            `json:"turns_over_segment_limit"`
	DuplicateIDsInQ       int            `json:"duplicate_session_ids_within_question"`
	SessionOccurrences    int            `json:"session_id_occurrences"`
	UniqueSessionIDs      int            `json:"unique_session_ids"`
	UniqueSessionContents int            `json:"unique_session_contents"`     // exact input bytes; reuse potential only
	TypeCounts            map[string]int `json:"type_counts,omitempty"`       // private audit only
	AbstentionCount       int            `json:"abstention_count,omitempty"`  // private audit only
	AnswerTypes           map[string]int `json:"answer_json_types,omitempty"` // private audit only
	Errors                []string       `json:"errors,omitempty"`            // non-empty means no export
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
