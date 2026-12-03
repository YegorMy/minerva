package model

// LeafID selects a branch tip. An empty LeafID uses the provider-selected tip.
type MemoryStatusRequest struct {
	SpaceID        string `json:"space_id"`
	ConversationID string `json:"conversation_id"`
	LeafID         string `json:"leaf_id,omitempty"`
}

func (r MemoryStatusRequest) Validate() error {
	if r.SpaceID == "" || r.ConversationID == "" {
		return &taskRule{ErrInvalid, "space_id and conversation_id are required"}
	}
	return nil
}

// The marker reports these IDs. Revisions are their readable current heads,
// not a revision manifest of the host's input at the time of compaction.
type PreservedSegment struct {
	Head   *SourceRef `json:"head,omitempty"`
	Anchor *SourceRef `json:"anchor,omitempty"`
	Tail   *SourceRef `json:"tail,omitempty"`
}

type MemoryStatus struct {
	ConversationID string            `json:"conversation_id"`
	Leaf           *SourceRef        `json:"leaf,omitempty"`
	Scope          string            `json:"scope"`
	Accuracy       string            `json:"accuracy"`
	Reason         string            `json:"reason"`
	Boundary       *SourceRef        `json:"boundary,omitempty"`
	Summary        *SourceRef        `json:"summary,omitempty"`
	Preserved      *PreservedSegment `json:"preserved_segment,omitempty"`
}
