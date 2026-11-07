// Package model defines provider- and storage-independent Minerva records.
package model

import (
	"encoding/json"
	"errors"
	"time"
)

var (
	ErrNotFound = errors.New("record not found")
	ErrDenied   = errors.New("permission denied")
	ErrConflict = errors.New("revision conflict")
	ErrDeleted  = errors.New("content deleted")
	ErrInvalid  = errors.New("invalid input")
)

// Auth is constructed by trusted application bootstrapping, never imported data.
// The local CLI uses Owner=true. Embedded clients may only receive scoped Auth.
type Auth struct {
	Principal string
	Owner     bool
	Spaces    []string
	Writable  bool
}

type Conversation struct {
	ID         string `json:"id"`
	SpaceID    string `json:"space_id"`
	Provider   string `json:"provider"`
	Origin     string `json:"origin"`
	ExternalID string `json:"external_id"`
	Title      string `json:"title"`
	ParentID   string `json:"parent_id,omitempty"`
}

type Part struct {
	SourceID string          `json:"source_part_id,omitempty"`
	Kind     string          `json:"kind"`
	Text     string          `json:"text,omitempty"`
	CallID   string          `json:"call_id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Raw      json.RawMessage `json:"raw,omitempty"`
}

type Event struct {
	ID             string          `json:"id"`
	ConversationID string          `json:"conversation_id"`
	ExternalID     string          `json:"external_id"`
	ParentID       string          `json:"parent_id,omitempty"`
	Revision       int64           `json:"revision"`
	Ordinal        int64           `json:"ordinal"`
	Role           string          `json:"role"`
	Kind           string          `json:"kind"`
	OccurredAt     *time.Time      `json:"occurred_at,omitempty"`
	RecordedAt     time.Time       `json:"recorded_at"`
	Parts          []Part          `json:"parts"`
	Raw            json.RawMessage `json:"raw,omitempty"`
	ArtifactID     string          `json:"artifact_id"`
	Locator        string          `json:"locator"`
}

type SourceRef struct {
	EventID  string `json:"event_id"`
	Revision int64  `json:"revision"`
}

type Memory struct {
	ID         string      `json:"id"`
	SpaceID    string      `json:"space_id"`
	Revision   int64       `json:"revision"`
	Kind       string      `json:"kind"`
	Status     string      `json:"status"`
	Statement  string      `json:"statement"`
	Refs       []SourceRef `json:"source_refs"`
	Author     string      `json:"author"`
	Reason     string      `json:"reason,omitempty"`
	RecordedAt time.Time   `json:"recorded_at"`
}

type MemoryWrite struct {
	ID               string      `json:"id,omitempty"`
	SpaceID          string      `json:"space_id"`
	ExpectedRevision int64       `json:"expected_revision,omitempty"`
	Kind             string      `json:"kind"`
	Status           string      `json:"status"`
	Statement        string      `json:"statement"`
	Refs             []SourceRef `json:"source_refs"`
	Reason           string      `json:"reason,omitempty"`
	RequestID        string      `json:"request_id"`
}

type SearchQuery struct {
	Text     string `json:"text"`
	SpaceID  string `json:"space_id"`
	Provider string `json:"provider,omitempty"`
	Role     string `json:"role,omitempty"`
	Limit    int    `json:"limit"`
}

type Hit struct {
	Ref            SourceRef `json:"ref"`
	ConversationID string    `json:"conversation_id"`
	Title          string    `json:"title"`
	Role           string    `json:"role"`
	Excerpt        string    `json:"excerpt"`
	Representation string    `json:"representation"`
	Score          float64   `json:"score"`
}

type SearchPage struct {
	Status    string `json:"status"`
	Results   []Hit  `json:"results"`
	Truncated bool   `json:"truncated"`
	Route     string `json:"route"`
}

type ImportReceipt struct {
	RunID     string `json:"run_id"`
	Status    string `json:"status"`
	Provider  string `json:"provider"`
	Created   int    `json:"created"`
	Revised   int    `json:"revised"`
	Unchanged int    `json:"unchanged"`
	Warnings  int    `json:"warnings"`
}
