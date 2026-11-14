package longmemeval

import (
	"encoding/json"
	"fmt"
	"strings"
)

// DatasetFile is the file name of the default (S) dataset variant.
const DatasetFile = "longmemeval_s_cleaned.json"

// AbstentionSuffix marks abstention instances in the original question_id. It is evaluator-side
// knowledge and must never reach a model-visible artifact.
const AbstentionSuffix = "_abs"

// RawTurn is one turn of a haystack session. HasAnswer is the evidence flag; it is optional in the
// dataset and is read only into the private evaluation map.
type RawTurn struct {
	Role      string `json:"role"`
	Content   string `json:"content"`
	HasAnswer *bool  `json:"has_answer,omitempty"`
}

// RawItem is one question instance of longmemeval_s_cleaned.json. Answer keeps the original JSON
// scalar (string or number) untouched. Haystack lists must have equal length (audit-checked).
type RawItem struct {
	QuestionID         string          `json:"question_id"`
	QuestionType       string          `json:"question_type"`
	Question           string          `json:"question"`
	Answer             json.RawMessage `json:"answer"`
	QuestionDate       string          `json:"question_date"`
	HaystackSessionIDs []string        `json:"haystack_session_ids"`
	HaystackDates      []string        `json:"haystack_dates"`
	HaystackSessions   [][]RawTurn     `json:"haystack_sessions"`
	AnswerSessionIDs   []string        `json:"answer_session_ids"`
}

// IsAbstention reports whether the original question id carries the abstention suffix.
func (r RawItem) IsAbstention() bool { return strings.HasSuffix(r.QuestionID, AbstentionSuffix) }

// Validate checks the structural invariants the importer relies on. It is a stub for the
// checkpoint: shape errors only, never repair or skipping.
func (r RawItem) Validate() error {
	n := len(r.HaystackSessions)
	if r.QuestionID == "" {
		return fmt.Errorf("empty question_id")
	}
	if len(r.HaystackSessionIDs) != n || len(r.HaystackDates) != n {
		return fmt.Errorf("question %q: haystack list lengths differ (%d ids, %d dates, %d sessions)",
			r.QuestionID, len(r.HaystackSessionIDs), len(r.HaystackDates), n)
	}
	if len(r.Answer) == 0 {
		return fmt.Errorf("question %q: missing answer", r.QuestionID)
	}
	return nil
}
