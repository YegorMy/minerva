package model

import (
	"time"

	"github.com/YegorMy/minerva/runner"
)

// ---------------------------------------------------------------------------
// time binding (§2.2)

// TimeBinding is the versioned source/corpus calendar-zone binding stored with a split store.
type TimeBinding struct {
	Version   string `json:"version"` // TimeBindingVersion
	Provider  string `json:"provider"`
	Origin    string `json:"origin"`
	ScopeKind string `json:"scope_kind"` // source|corpus
	ScopeID   string `json:"scope_id"`
	Zone      string `json:"zone"` // IANA name
}

// Validate checks the shape; the zone name must load.
func (b TimeBinding) Validate() error {
	if b.Version != TimeBindingVersion {
		return invalid("time binding: version %q", b.Version)
	}
	if b.ScopeKind != "source" && b.ScopeKind != "corpus" {
		return invalid("time binding: scope kind %q", b.ScopeKind)
	}
	if b.Provider == "" || b.Origin == "" || b.ScopeID == "" {
		return invalid("time binding: provider, origin and scope id are required")
	}
	if b.Zone == "" || b.Zone == "Local" {
		return invalid("time binding: zone must be an explicit IANA name")
	}
	if _, err := time.LoadLocation(b.Zone); err != nil {
		return invalid("time binding: zone %q: %v", b.Zone, err)
	}
	return nil
}

// SHA256 is the "time-binding/1" digest of the named struct.
func (b TimeBinding) SHA256() string { return domainDigest(TimeBindingVersion, b) }

// ---------------------------------------------------------------------------
// config -> ConfigID (§3.1)

// ConfigID is a 64-hex identity of an ExtractionConfig. It is a string alias so the
// ID() method and the PlanReplacement/WorkKey parameters agree.
type ConfigID = string

// ExtractionConfig is the immutable configuration of extraction; any change is a new ConfigID.
type ExtractionConfig struct {
	Version           string         `json:"version"` // ConfigVersion
	PromptSHA256      string         `json:"prompt_sha256"`
	SchemaSHA256      string         `json:"schema_sha256"` // sha256(runner.Schema.Canonical())
	OutputSchemaVer   string         `json:"output_schema_ver"`
	RunnerProfile     runner.Profile `json:"runner_profile"`
	RunnerProfileID   string         `json:"runner_profile_id"` // RunnerProfileDigest(RunnerProfile)
	SegmentationSpec  string         `json:"segmentation_spec"` // segment.SpecSHA256()
	SegmentBytes      int            `json:"segment_bytes"`
	WireFormat        string         `json:"wire_format"`
	VisibleParts      string         `json:"visible_parts"`
	MappingVersion    string         `json:"mapping_version"`
	ResolverVersion   string         `json:"resolver_version"`
	ApplyPolicy       string         `json:"apply_policy"`
	TimePolicy        string         `json:"time_policy"`
	TimeBindingSHA256 string         `json:"time_binding_sha256"` // "" = no binding (zone unknown)
	SourceNamespace   string         `json:"source_namespace"`
}

// RunnerProfileDigest is the sha256 of the JSON encoding of a profile.
func RunnerProfileDigest(p runner.Profile) string { return domainDigest("runner-profile/1", p) }

// Validate checks required fields and that RunnerProfileID matches the full profile.
func (c ExtractionConfig) Validate() error {
	if c.Version != ConfigVersion {
		return invalid("extraction config: version %q", c.Version)
	}
	for name, h := range map[string]string{"prompt_sha256": c.PromptSHA256, "schema_sha256": c.SchemaSHA256, "runner_profile_id": c.RunnerProfileID, "segmentation_spec": c.SegmentationSpec} {
		if !isHex64(h) {
			return invalid("extraction config: %s is not a sha256", name)
		}
	}
	if c.TimeBindingSHA256 != "" && !isHex64(c.TimeBindingSHA256) {
		return invalid("extraction config: time_binding_sha256 is not a sha256")
	}
	if c.RunnerProfileID != RunnerProfileDigest(c.RunnerProfile) {
		return invalid("extraction config: runner profile id does not match the profile")
	}
	if c.SegmentBytes <= 0 {
		return invalid("extraction config: segment_bytes must be positive")
	}
	for name, v := range map[string]string{"output_schema_ver": c.OutputSchemaVer, "wire_format": c.WireFormat, "visible_parts": c.VisibleParts,
		"mapping_version": c.MappingVersion, "resolver_version": c.ResolverVersion, "apply_policy": c.ApplyPolicy, "time_policy": c.TimePolicy, "source_namespace": c.SourceNamespace} {
		if v == "" {
			return invalid("extraction config: %s is empty", name)
		}
	}
	return nil
}

// ID is the "extraction-config/1" digest of the named struct.
func (c ExtractionConfig) ID() string { return domainDigest(ConfigVersion, c) }

// ---------------------------------------------------------------------------
// window, work, epoch (§3.2)

// WindowKey is the sha256 identity of a window: the exact wire bytes plus source ranges.
type WindowKey string

// WindowKeySlice is the identity view of a WindowSlice (alias, time and zone are not part of it).
type WindowKeySlice struct {
	EventID       string `json:"event_id"`
	EventRevision int64  `json:"event_revision"`
	PartIndex     int    `json:"part_index"`
	Start         int    `json:"start"`
	End           int    `json:"end"`
	PartSHA256    string `json:"part_sha256"`
}

// WindowKeyInput is the canonical object hashed into a WindowKey.
type WindowKeyInput struct {
	SegmentationSpec string           `json:"segmentation_spec"`
	SegmentBytes     int              `json:"segment_bytes"`
	WireFormat       string           `json:"wire_format"`
	ConversationID   string           `json:"conversation_id"`
	ContextID        string           `json:"context_id"`
	WireSHA256       string           `json:"wire_sha256"`
	Slices           []WindowKeySlice `json:"slices"`
}

// ComputeWindowKey hashes the input under "window-key/1". The ordinal never enters.
func ComputeWindowKey(in WindowKeyInput) WindowKey {
	in.Slices = nz(in.Slices)
	return WindowKey(domainDigest("window-key/1", in))
}

type workKeyInput struct {
	SpaceID        string `json:"space_id"`
	Principal      string `json:"principal"`
	ConversationID string `json:"conversation_id"`
	WindowKey      string `json:"window_key"`
	ConfigID       string `json:"config_id"`
}

// WorkKey is the logical work: window x configuration x space x principal. It does not
// depend on job, attempt, ordinal or time.
func WorkKey(spaceID, principal, conversationID string, w WindowKey, cfg ConfigID) string {
	return domainDigest("extraction-work/2", workKeyInput{spaceID, principal, conversationID, string(w), cfg})
}

// WorkEpoch addresses one execution generation of a work. Epoch >= 1.
type WorkEpoch struct {
	WorkKey string `json:"work_key"`
	Epoch   int64  `json:"epoch"`
}

// Validate checks the shape.
func (e WorkEpoch) Validate() error {
	if !isHex64(e.WorkKey) || e.Epoch < 1 {
		return invalid("work epoch: need a 64-hex work key and epoch >= 1")
	}
	return nil
}

// ---------------------------------------------------------------------------
// source manifest (§4.1)

// ReadStatus is the outcome class of reading a source.
type ReadStatus string

const (
	ReadOK          ReadStatus = "ok"
	ReadDenied      ReadStatus = "denied"
	ReadGone        ReadStatus = "gone"
	ReadTombstoned  ReadStatus = "tombstoned"
	ReadUnavailable ReadStatus = "unavailable" // temporary failure or incomplete read; never gone
)

// ManifestEvent is one event of the visible path.
type ManifestEvent struct {
	EventID       string     `json:"event_id"`
	Revision      int64      `json:"revision"`
	ParentEventID string     `json:"parent_event_id"`
	Role          string     `json:"role"` // user|assistant|tool|system
	OccurredAt    *time.Time `json:"occurred_at"`
	Zone          string     `json:"zone"` // IANA; "" = unknown
	// SourceTime carries precision and source of the event time (time-policy/2). Nil for events
	// without one; an instant one equals OccurredAt, a day one leaves OccurredAt nil.
	SourceTime *SourceTime `json:"source_time,omitempty"`
	Ordinal    int64       `json:"ordinal"`
	// Speaker is the author name of the source message, if any. It is wire metadata taken from the
	// source revision (so covered by the revision) and stays out of SourceDigest.
	Speaker *string `json:"-"`
}

// ManifestPart is one visible part of the path.
type ManifestPart struct {
	EventID    string `json:"event_id"`
	Revision   int64  `json:"revision"`
	PartIndex  int    `json:"part_index"`
	Kind       string `json:"kind"`
	TextBytes  int    `json:"text_bytes"`
	TextSHA256 string `json:"text_sha256"`
}

// WindowSlice is one wire event of a window: a whole part or a rune-aligned slice of it.
type WindowSlice struct {
	Alias         string      `json:"alias"`
	EventID       string      `json:"event_id"`
	Role          string      `json:"role"`
	EventRevision int64       `json:"event_revision"`
	PartIndex     int         `json:"part_index"`
	Start         int         `json:"start"` // bytes of Part.Text
	End           int         `json:"end"`
	Sliced        bool        `json:"sliced"`
	PartSHA256    string      `json:"part_sha256"`
	OccurredAt    *time.Time  `json:"occurred_at"`
	Zone          string      `json:"zone"`                  // IANA from ManifestEvent.Zone; not part of WindowKey
	SourceTime    *SourceTime `json:"source_time,omitempty"` // from ManifestEvent; a day one has nil OccurredAt
}

// WindowRef is one extraction window of a manifest.
type WindowRef struct {
	Key        WindowKey     `json:"key"`
	Ordinal    int           `json:"ordinal"` // display only
	WireSHA256 string        `json:"wire_sha256"`
	WireBytes  int           `json:"wire_bytes"`
	Slices     []WindowSlice `json:"slices"`
}

// KeySlices returns the identity view of the slices.
func (w WindowRef) KeySlices() []WindowKeySlice {
	out := make([]WindowKeySlice, 0, len(w.Slices))
	for _, s := range w.Slices {
		out = append(out, WindowKeySlice{s.EventID, s.EventRevision, s.PartIndex, s.Start, s.End, s.PartSHA256})
	}
	return out
}

// SourceManifest describes ordered source events and how their visible parts are cut.
// Claude uses the chronological session log; other providers use the selected branch.
// ParentEventID always retains canonical lineage, not an invented projection edge.
type SourceManifest struct {
	Version           string          `json:"version"`
	SpaceID           string          `json:"space_id"`
	ConversationID    string          `json:"conversation_id"`
	ContextID         string          `json:"context_id"`
	Provider          string          `json:"provider"`
	Origin            string          `json:"origin"`
	ActiveLeafEventID string          `json:"active_leaf_event_id"` // "" = unknown
	Path              []ManifestEvent `json:"path"`
	Parts             []ManifestPart  `json:"parts"`
	ProjectionVersion string          `json:"projection_version"`
	TimeBindingSHA256 string          `json:"time_binding_sha256"`
	ProbeSHA256       string          `json:"probe_sha256,omitempty"`      // outside SourceDigest
	SourceDigest      string          `json:"source_digest,omitempty"`     // see ComputeSourceDigest
	WindowSetDigest   string          `json:"window_set_digest,omitempty"` // "" before segmentation
	Windows           []WindowRef     `json:"windows,omitempty"`           // outside SourceDigest
}

type sourceDigestInput struct {
	Version           string          `json:"version"`
	SpaceID           string          `json:"space_id"`
	ConversationID    string          `json:"conversation_id"`
	ContextID         string          `json:"context_id"`
	Provider          string          `json:"provider"`
	Origin            string          `json:"origin"`
	ActiveLeafEventID string          `json:"active_leaf_event_id"`
	Path              []ManifestEvent `json:"path"`
	Parts             []ManifestPart  `json:"parts"`
	ProjectionVersion string          `json:"projection_version"`
	TimeBindingSHA256 string          `json:"time_binding_sha256"`
}

// ComputeSourceDigest hashes what is visible: every field except ProbeSHA256, SourceDigest,
// WindowSetDigest and Windows. The path order is semantic and kept.
func (m SourceManifest) ComputeSourceDigest() string {
	path := make([]ManifestEvent, len(m.Path))
	for i, e := range m.Path {
		if e.OccurredAt != nil {
			t := e.OccurredAt.UTC()
			e.OccurredAt = &t
		}
		path[i] = e
	}
	return domainDigest("source-digest/1", sourceDigestInput{m.Version, m.SpaceID, m.ConversationID, m.ContextID, m.Provider, m.Origin,
		m.ActiveLeafEventID, path, nz(m.Parts), m.ProjectionVersion, m.TimeBindingSHA256})
}

type windowSetEntry struct {
	Key        WindowKey `json:"key"`
	WireSHA256 string    `json:"wire_sha256"`
	WireBytes  int       `json:"wire_bytes"`
}

type windowSetInput struct {
	SourceDigest     string           `json:"source_digest"`
	SegmentationSpec string           `json:"segmentation_spec"`
	SegmentBytes     int              `json:"segment_bytes"`
	WireFormat       string           `json:"wire_format"`
	Windows          []windowSetEntry `json:"windows"`
}

// ComputeWindowSetDigest hashes how a source was cut: the source digest, the segmentation
// settings and the ordered window identities (key, wire hash, wire size).
func ComputeWindowSetDigest(sourceDigest, spec string, segmentBytes int, wireFormat string, windows []WindowRef) string {
	es := make([]windowSetEntry, 0, len(windows))
	for _, w := range windows {
		es = append(es, windowSetEntry{w.Key, w.WireSHA256, w.WireBytes})
	}
	return domainDigest("window-set/1", windowSetInput{sourceDigest, spec, segmentBytes, wireFormat, es})
}

// ConversationProbe is the cheap change signal of one conversation.
type ConversationProbe struct {
	ConversationID string     `json:"conversation_id"`
	Provider       string     `json:"provider"`
	Origin         string     `json:"origin"`
	ProbeSHA256    string     `json:"probe_sha256"`
	Status         ReadStatus `json:"status"`
	Reason         ReasonCode `json:"reason,omitempty"`
}
