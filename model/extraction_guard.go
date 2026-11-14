package model

import (
	"sort"
)

// ---------------------------------------------------------------------------
// guards (§6.2)

// GuardSource is one source revision captured by a guard.
type GuardSource struct {
	EventID    string   `json:"event_id"`
	Revision   int64    `json:"revision"`
	PartSHA256 []string `json:"part_sha256"` // by PartIndex
}

// JobGuard is the immutable per-(WorkKey, Epoch) capture.
type JobGuard struct {
	SpaceID         string        `json:"space_id"`
	Principal       string        `json:"principal"`
	ConversationID  string        `json:"conversation_id"`
	WorkKey         string        `json:"work_key"`
	Epoch           int64         `json:"epoch"`
	SourceDigest    string        `json:"source_digest"`
	WindowSetDigest string        `json:"window_set_digest"`
	WindowKey       WindowKey     `json:"window_key"`
	ProbeSHA256     string        `json:"probe_sha256"`
	ActiveLeaf      string        `json:"active_leaf"`
	Sources         []GuardSource `json:"sources"`
	CorrectionsSeen []string      `json:"corrections_seen"`
	// Watermarks are audit only and never a check condition; they are not hashed.
	CorpusWM  int64 `json:"-"`
	ControlWM int64 `json:"-"`
	MemoryWM  int64 `json:"-"`
}

func (g JobGuard) canonical() JobGuard {
	srcs := make([]GuardSource, len(g.Sources))
	for i, s := range g.Sources {
		s.PartSHA256 = nz(s.PartSHA256)
		srcs[i] = s
	}
	g.Sources = srcs // window order is semantic (path order); kept
	cs := append([]string(nil), g.CorrectionsSeen...)
	sort.Strings(cs)
	g.CorrectionsSeen = nz(cs)
	return g
}

// SHA256 is the "job-guard/1" digest.
func (g JobGuard) SHA256() string { return domainDigest("job-guard/1", g.canonical()) }

// OwnedCAS names an owned belief revision and the head the writer expects.
type OwnedCAS struct {
	Ref              MemoryRef `json:"ref"`
	ExpectedRevision int64     `json:"expected_revision"`
}

// SourceConfirm is an authoritative source status for a set guard.
type SourceConfirm struct {
	ConversationID string     `json:"conversation_id"`
	SourceDigest   string     `json:"source_digest"`
	Status         ReadStatus `json:"status"` // ok|gone|tombstoned; denied and unavailable never make a guard
}

// SetGuard is the set/ownership/source guard, mandatory for every replacement incl. retire-only.
type SetGuard struct {
	SpaceID          string          `json:"space_id"`
	Principal        string          `json:"principal"`
	ConfigID         string          `json:"config_id"`
	SetID            string          `json:"set_id"`
	Sources          []SourceConfirm `json:"sources"`
	OwnershipVersion int64           `json:"ownership_version"`
	Retire           []OwnedCAS      `json:"retire"`
	// Uninstall is the exact set of window installations retired (omitted when empty).
	Uninstall []WorkEpoch `json:"uninstall,omitempty"`
}

func (g SetGuard) canonical() SetGuard {
	s := append([]SourceConfirm(nil), g.Sources...)
	sort.Slice(s, func(i, j int) bool { return s[i].ConversationID < s[j].ConversationID })
	r := append([]OwnedCAS(nil), g.Retire...)
	sort.Slice(r, func(i, j int) bool { return refLess(r[i].Ref, r[j].Ref) })
	g.Sources, g.Retire = nz(s), nz(r)
	u := append([]WorkEpoch(nil), g.Uninstall...)
	sort.Slice(u, func(i, j int) bool {
		if u[i].WorkKey != u[j].WorkKey {
			return u[i].WorkKey < u[j].WorkKey
		}
		return u[i].Epoch < u[j].Epoch
	})
	g.Uninstall = u
	return g
}

// SHA256 is the "set-guard/1" digest.
func (g SetGuard) SHA256() string { return domainDigest("set-guard/1", g.canonical()) }

// Validate rejects an unusable set guard: an empty source list or a denied/unavailable
// confirmation never permits archiving.
func (g SetGuard) Validate() error {
	if g.SpaceID == "" || g.Principal == "" || !isHex64(g.ConfigID) || g.OwnershipVersion < 0 {
		return invalid("set guard: space, principal, config id and ownership version are required")
	}
	if len(g.Sources) == 0 {
		return invalid("set guard: an empty source list does not permit archiving")
	}
	seen := map[string]bool{}
	for _, s := range g.Sources {
		if s.ConversationID == "" || seen[s.ConversationID] {
			return invalid("set guard: empty or duplicate source")
		}
		seen[s.ConversationID] = true
		switch s.Status {
		case ReadOK, ReadGone, ReadTombstoned:
		default:
			return invalid("set guard: source status %q cannot be guarded", s.Status)
		}
		if s.Status == ReadOK && !isHex64(s.SourceDigest) {
			return invalid("set guard: an ok source needs its digest")
		}
	}
	for _, u := range g.Uninstall {
		if err := u.Validate(); err != nil {
			return err
		}
	}
	for _, r := range g.Retire {
		if err := validBeliefRef(r.Ref); err != nil {
			return err
		}
		if r.ExpectedRevision < r.Ref.Revision {
			return invalid("set guard: expected head below the owned revision")
		}
	}
	return nil
}

// ApplyGuard is the only guard form ApplyGuarded sees.
type ApplyGuard struct {
	Parts []JobGuard `json:"parts"` // one per PlanOutput; empty for retire-only
	Set   SetGuard   `json:"set"`   // mandatory for every plan with a Set (replacement), even with empty Parts
}

// SHA256 is the "apply-guard/1" digest over parts (sorted by WorkKey, Epoch) and the set guard.
func (g ApplyGuard) SHA256() string {
	ps := make([]JobGuard, len(g.Parts))
	for i, p := range g.Parts {
		ps[i] = p.canonical()
	}
	sort.Slice(ps, func(i, j int) bool {
		if ps[i].WorkKey != ps[j].WorkKey {
			return ps[i].WorkKey < ps[j].WorkKey
		}
		return ps[i].Epoch < ps[j].Epoch
	})
	return domainDigest("apply-guard/1", ApplyGuard{nz(ps), g.Set.canonical()})
}

// CheckCompatible verifies that the guard covers the plan exactly: the set guard matches the
// plan's identity and ownership version; its source confirmations cover exactly the plan's
// conversations with the plan's digests; every part is bound to one plan conversation (whose
// confirmation must be ok: a gone or tombstoned source authorizes retirement only, never a
// new output), to the work key recomputed from that conversation and window, and to the plan
// configuration; retire CAS entries and uninstalls match the plan exactly. It does not replace
// the transactional comparison with persisted authority.
func (g ApplyGuard) CheckCompatible(p ApplyPlan) error {
	if err := g.Set.Validate(); err != nil {
		return err
	}
	stale := func() error { return &StaleError{Reason: ReasonHeldGuardIncompatible} }
	c := p.Canonical()
	if g.Set.SpaceID != c.SpaceID || g.Set.Principal != c.Principal || g.Set.ConfigID != c.ConfigID ||
		g.Set.SetID != c.SetID || g.Set.OwnershipVersion != c.OwnershipVersion {
		return stale()
	}
	// exact source coverage
	if len(g.Set.Sources) != len(c.Sources) {
		return stale()
	}
	digest := map[string]string{}
	status := map[string]ReadStatus{}
	for _, s := range c.Sources {
		digest[s.ConversationID] = s.SourceDigest
	}
	for _, s := range g.Set.Sources {
		d, ok := digest[s.ConversationID]
		if !ok || (s.Status == ReadOK || s.SourceDigest != "") && s.SourceDigest != d {
			return stale()
		}
		status[s.ConversationID] = s.Status
	}
	if len(g.Parts) != len(c.Outputs) {
		return stale()
	}
	parts := append([]JobGuard(nil), g.Parts...)
	sort.Slice(parts, func(i, j int) bool {
		if parts[i].WorkKey != parts[j].WorkKey {
			return parts[i].WorkKey < parts[j].WorkKey
		}
		return parts[i].Epoch < parts[j].Epoch
	})
	for i, o := range c.Outputs {
		pt := parts[i]
		if pt.WorkKey != o.WorkKey || pt.Epoch != o.Epoch || pt.SpaceID != c.SpaceID || pt.Principal != c.Principal {
			return stale()
		}
		d, ok := digest[pt.ConversationID]
		if !ok || pt.SourceDigest != d || status[pt.ConversationID] != ReadOK || pt.WindowSetDigest == "" ||
			pt.WorkKey != WorkKey(c.SpaceID, c.Principal, pt.ConversationID, pt.WindowKey, c.ConfigID) {
			return stale()
		}
	}
	retire := map[OwnedCAS]bool{}
	for _, r := range g.Set.Retire {
		retire[r] = true
	}
	if len(g.Set.Retire) != len(c.Retire) || len(retire) != len(c.Retire) {
		return stale()
	}
	for _, r := range c.Retire {
		if !retire[OwnedCAS{r.Ref, r.ExpectedRevision}] {
			return stale()
		}
	}
	if len(g.Set.Uninstall) != len(c.Uninstall) {
		return stale()
	}
	un := map[WorkEpoch]bool{}
	for _, u := range g.Set.Uninstall {
		un[u] = true
	}
	for _, u := range c.Uninstall {
		if !un[u.WorkEpoch()] {
			return stale()
		}
	}
	return nil
}

// CanonicalJSON is the UTF-8 form that ApplyGuard.SHA256 hashes (after its domain tag).
func (g ApplyGuard) CanonicalJSON() []byte {
	ps := make([]JobGuard, len(g.Parts))
	for i, p := range g.Parts {
		ps[i] = p.canonical()
	}
	sort.Slice(ps, func(i, j int) bool {
		if ps[i].WorkKey != ps[j].WorkKey {
			return ps[i].WorkKey < ps[j].WorkKey
		}
		return ps[i].Epoch < ps[j].Epoch
	})
	return canonicalJSON(ApplyGuard{nz(ps), g.Set.canonical()})
}
