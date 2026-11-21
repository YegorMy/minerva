package model

import "slices"

// TaskLinkChanges records the changes requested by this one revision.
type TaskLinkChanges struct {
	Add    []string `json:"add,omitempty"`
	Remove []string `json:"remove,omitempty"`
}

func sortedIDs(ids []string) []string {
	out := slices.Clone(ids)
	slices.Sort(out)
	return slices.Compact(out)
}

func (d TaskLinkChanges) validate(w BeliefWrite) error {
	if w.ID == "" || w.Note == nil || !TaskKind(w.RecordKind) || w.Status != StatusActive {
		return ErrTaskLinkUpdate
	}
	add := make(map[string]bool, len(d.Add))
	for _, id := range d.Add {
		if id == "" || id == w.ID {
			return ErrTaskLinkIDs
		}
		add[id] = true
	}
	for _, id := range d.Remove {
		if id == "" || id == w.ID || add[id] {
			return ErrTaskLinkIDs
		}
	}
	return nil
}

type RelatedTask struct {
	ID          string `json:"id"`
	Statement   string `json:"statement"`
	ContextID   string `json:"context_id"`
	ContextName string `json:"context_name"`
	Closed      bool   `json:"closed"`
}
