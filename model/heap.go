package model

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
