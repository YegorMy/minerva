package model

import "fmt"

var ErrHeapUnpublished = fmt.Errorf("no heap generation has been published for this space: %w", ErrNotFound)

// HeapStatus describes the active snapshot, including stored assignments that
// may since have been superseded. Member reads always check current revisions.
type HeapStatus struct {
	LabelVersion     string `json:"label_version,omitempty"`
	SpaceID          string `json:"space_id"`
	Status           string `json:"status"`
	Generation       string `json:"generation,omitempty"`
	InputVector      string `json:"input_vector,omitempty"`
	Algorithm        string `json:"algorithm,omitempty"`
	CorpusWatermark  int64  `json:"corpus_watermark"`
	ControlWatermark int64  `json:"control_watermark"`
	Nodes            [4]int `json:"nodes"`
	Vector           int    `json:"vector"`
	Attached         int    `json:"attached"`
	Unassigned       int    `json:"unassigned"`
}

type HeapNode struct {
	Level         int        `json:"level"`
	Node          int        `json:"node"`
	Size          int        `json:"size_at_build"`
	Terms         []string   `json:"terms"`
	SingleMessage bool       `json:"single_message,omitempty"`
	PreviewRef    *SourceRef `json:"preview_ref,omitempty"`
}
type HeapCursor struct {
	Generation  string `json:"generation"`
	Level       int    `json:"level"`
	Node        *int   `json:"node,omitempty"`
	AfterNode   int    `json:"after_node,omitempty"`
	AfterMember int64  `json:"after_member,omitempty"`
}
type HeapBrowseRequest struct {
	SpaceID  string      `json:"space_id"`
	Level    int         `json:"level"`
	Node     *int        `json:"node,omitempty"`
	Limit    int         `json:"limit,omitempty"`
	MaxBytes int         `json:"max_bytes,omitempty"`
	Cursor   *HeapCursor `json:"cursor,omitempty"`
}

func (r HeapBrowseRequest) Validate(open bool) error {
	if r.SpaceID == "" || r.Level < 0 || r.Level > 4 || r.Limit < 0 || r.Limit > 50 || r.MaxBytes < 0 || r.MaxBytes > 32768 || open != (r.Node != nil) {
		return ErrInvalid
	}
	if r.Node == nil && r.Level == 0 || r.Node != nil && (*r.Node < 0 || r.Level == 0 && *r.Node != 0) {
		return ErrInvalid
	}
	if c := r.Cursor; c != nil {
		if c.Generation == "" || c.Level != r.Level || (c.Node == nil) != (r.Node == nil) || c.Node != nil && *c.Node != *r.Node || c.AfterNode < 0 {
			return ErrInvalid
		}
		if open && r.Level <= 1 {
			if c.AfterMember <= 0 || c.AfterNode != 0 {
				return ErrInvalid
			}
		} else if c.AfterMember != 0 {
			return ErrInvalid
		}
	}
	return nil
}

type HeapPage struct {
	Generation string          `json:"generation"`
	Node       *HeapNode       `json:"node,omitempty"`
	Nodes      []HeapNode      `json:"nodes,omitempty"`
	Examples   []SourceMessage `json:"examples,omitempty"`
	Next       *HeapCursor     `json:"next,omitempty"`
}
type HeapPathRequest struct {
	SpaceID string    `json:"space_id"`
	Source  SourceRef `json:"source"`
}

func (r HeapPathRequest) Validate() error {
	if r.SpaceID == "" || r.Source.EventID == "" || r.Source.Revision < 1 {
		return ErrInvalid
	}
	return nil
}

type HeapPath struct {
	Generation string         `json:"generation"`
	Status     string         `json:"status"`
	How        string         `json:"how,omitempty"`
	Nodes      []HeapNode     `json:"nodes,omitempty"`
	Preview    *SourceMessage `json:"preview,omitempty"`
}
