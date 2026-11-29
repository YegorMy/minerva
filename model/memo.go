package model

import "time"

// DefaultPinBudget applies independently to the global memo and the project memo.
const DefaultPinBudget = 2000

type PinUsage struct {
	Scope      string `json:"scope"`
	Tokens     int    `json:"tokens"`
	Budget     int    `json:"budget"`
	OverBudget bool   `json:"over_budget"`
	Hint       string `json:"hint,omitempty"`
}

type MemoRequest struct {
	SpaceID     string `json:"space_id"`
	ContextName string `json:"context_name,omitempty"`
	Budget      int    `json:"budget,omitempty"` // zero selects DefaultPinBudget
}

type MemoResult struct {
	Global  MemoSection  `json:"global"`
	Context *MemoSection `json:"context,omitempty"`
}

type MemoSection struct {
	ContextID string      `json:"context_id,omitempty"`
	Name      string      `json:"name,omitempty"`
	Entries   []MemoEntry `json:"entries"`
	Tokens    int         `json:"tokens"`
	Budget    int         `json:"budget"`
}

type MemoEntry struct {
	Ref       MemoryRef `json:"ref"`
	Kind      string    `json:"kind"`
	Statement string    `json:"statement"`
	Source    SpanRef   `json:"source"`
	UpdatedAt time.Time `json:"updated_at"`
	Tokens    int       `json:"tokens"`
}
