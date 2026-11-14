package model

import (
	"sort"
	"time"
)

// ---------------------------------------------------------------------------
// plan (§3.5)

// PlanOutput is one selected output a plan consumes.
type PlanOutput struct {
	WorkKey      string `json:"work_key"`
	Epoch        int64  `json:"epoch"`
	OutputSHA256 string `json:"output_sha256"`
}

// Member statuses of a plan.
const (
	PlanStatusActive     = StatusActive
	PlanStatusSuperseded = StatusSuperseded
)

// PlanMember is one write of a plan. RequestID, ID and Supersedes of Write stay empty; they
// are materialized later from the ApplyID.
type PlanMember struct {
	Key            MemberKey   `json:"key"`
	Write          BeliefWrite `json:"write"`
	SupersedesKeys []MemberKey `json:"supersedes_keys"`
	Status         string      `json:"status"` // active|superseded (born-superseded predecessor)
}

// PlanRetire archives one owned belief revision.
type PlanRetire struct {
	Ref              MemoryRef `json:"ref"`
	ExpectedRevision int64     `json:"expected_revision"`
	// Key names the owner: Kind=retire, Local=RetireLocal(Ref), (WorkKey, Epoch) of the owner.
	Key MemberKey `json:"key"`
}

// PlanUninstall retires the installation (marker and lineage entry) of one window of a
// conversation, independently of any belief revision: a committed-empty window owns no beliefs
// but its installation still has to move atomically with the replacement. (WorkKey, Epoch)
// is the exact installation being retired; WorkKey must be the work of (ConversationID,
// WindowKey) under the plan's space, principal and the configuration of the retired
// installation. ConfigID is that OLD configuration (a config change A->B retires A's work
// while the plan itself is for B) and is mandatory: Validate refuses an empty or malformed
// ConfigID and recomputes WorkKey from (conversation, window, ConfigID). It is never
// defaulted to the plan's or the current configuration.
type PlanUninstall struct {
	ConversationID string `json:"conversation_id"`
	WindowKey      string `json:"window_key"`
	WorkKey        string `json:"work_key"`
	Epoch          int64  `json:"epoch"`
	ConfigID       string `json:"config_id,omitempty"`
}

// WorkEpoch is the installation identity.
func (u PlanUninstall) WorkEpoch() WorkEpoch { return WorkEpoch{u.WorkKey, u.Epoch} }

func uninstallLess(a, b PlanUninstall) bool {
	if a.WorkKey != b.WorkKey {
		return a.WorkKey < b.WorkKey
	}
	return a.Epoch < b.Epoch
}

// PlanSource is a conversation (and its digest) the plan was derived from.
type PlanSource struct {
	ConversationID string `json:"conversation_id"`
	SourceDigest   string `json:"source_digest"`
}

// Plan kinds.
const (
	PlanItem        = "item"
	PlanGroup       = "group"
	PlanReplacement = "replacement"
)

// ApplyPlan is the symbolic, derived-ID-free description of one apply unit.
type ApplyPlan struct {
	Version   string       `json:"version"`
	Kind      string       `json:"kind"`
	SpaceID   string       `json:"space_id"`
	Principal string       `json:"principal"`
	ConfigID  string       `json:"config_id"`
	Outputs   []PlanOutput `json:"outputs"`
	Members   []PlanMember `json:"members"`
	Retire    []PlanRetire `json:"retire"`
	// Uninstall lists the window installations retired by a replacement (omitted from the
	// canonical form when empty, so plans without it keep their digests).
	Uninstall        []PlanUninstall `json:"uninstall,omitempty"`
	Sources          []PlanSource    `json:"sources"`
	OwnershipVersion int64           `json:"ownership_version"`
	SetID            string          `json:"set_id"`
}

func refLess(a, b MemoryRef) bool {
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	if a.ID != b.ID {
		return a.ID < b.ID
	}
	return a.Revision < b.Revision
}

type setIDInput struct {
	Outputs   []PlanOutput    `json:"outputs"`
	Retire    []PlanRetire    `json:"retire"`
	Uninstall []PlanUninstall `json:"uninstall,omitempty"`
}

// ComputeSetID is the identity of a replacement set: sorted Outputs plus sorted Retire plus
// the sorted window uninstalls (which, when absent, leave the digest unchanged).
func ComputeSetID(outputs []PlanOutput, retire []PlanRetire, uninstall ...PlanUninstall) string {
	o := append([]PlanOutput(nil), outputs...)
	sort.Slice(o, func(i, j int) bool {
		if o[i].WorkKey != o[j].WorkKey {
			return o[i].WorkKey < o[j].WorkKey
		}
		return o[i].Epoch < o[j].Epoch
	})
	r := append([]PlanRetire(nil), retire...)
	sort.Slice(r, func(i, j int) bool { return refLess(r[i].Ref, r[j].Ref) })
	u := append([]PlanUninstall(nil), uninstall...)
	sort.Slice(u, func(i, j int) bool { return uninstallLess(u[i], u[j]) })
	return domainDigest("apply-set/1", setIDInput{nz(o), nz(r), u})
}

// Canonical returns a deep-enough copy with every set sorted by its explicit key, Members in
// topological order (ties by Key) and times in UTC. SHA256 hashes this form, so the caller's
// slice order does not matter. A dependency cycle leaves the affected members at the end in
// Key order; Validate reports it.
func (p ApplyPlan) Canonical() ApplyPlan {
	c := p
	c.Outputs = append([]PlanOutput(nil), p.Outputs...)
	sort.Slice(c.Outputs, func(i, j int) bool {
		if c.Outputs[i].WorkKey != c.Outputs[j].WorkKey {
			return c.Outputs[i].WorkKey < c.Outputs[j].WorkKey
		}
		return c.Outputs[i].Epoch < c.Outputs[j].Epoch
	})
	c.Retire = append([]PlanRetire(nil), p.Retire...)
	sort.Slice(c.Retire, func(i, j int) bool { return refLess(c.Retire[i].Ref, c.Retire[j].Ref) })
	c.Uninstall = append([]PlanUninstall(nil), p.Uninstall...)
	sort.Slice(c.Uninstall, func(i, j int) bool { return uninstallLess(c.Uninstall[i], c.Uninstall[j]) })
	c.Sources = append([]PlanSource(nil), p.Sources...)
	sort.Slice(c.Sources, func(i, j int) bool { return c.Sources[i].ConversationID < c.Sources[j].ConversationID })
	ms := make([]PlanMember, len(p.Members))
	for i, m := range p.Members {
		m.SupersedesKeys = append([]MemberKey(nil), m.SupersedesKeys...)
		sort.Slice(m.SupersedesKeys, func(a, b int) bool { return m.SupersedesKeys[a].Less(m.SupersedesKeys[b]) })
		m.Write = canonicalPlanWrite(m.Write)
		ms[i] = m
	}
	c.Members = topoMembers(ms)
	c.Outputs, c.Retire, c.Sources = nz(c.Outputs), nz(c.Retire), nz(c.Sources)
	return c
}

func canonicalPlanWrite(w BeliefWrite) BeliefWrite {
	for _, t := range []**time.Time{&w.ValidFrom, &w.ValidUntil, &w.OccurredAt} {
		if *t != nil {
			u := (**t).UTC()
			*t = &u
		}
	}
	return w
}

func topoMembers(ms []PlanMember) []PlanMember {
	sort.Slice(ms, func(i, j int) bool { return ms[i].Key.Less(ms[j].Key) })
	placed := make(map[MemberKey]bool, len(ms))
	out := make([]PlanMember, 0, len(ms))
	rest := ms
	for len(rest) > 0 {
		pick := -1
		for i, m := range rest { // rest is in Key order, so the first ready member is the smallest
			ready := true
			for _, d := range m.SupersedesKeys {
				if !placed[d] {
					ready = false
					break
				}
			}
			if ready {
				pick = i
				break
			}
		}
		if pick < 0 {
			return append(out, rest...)
		}
		out = append(out, rest[pick])
		placed[rest[pick].Key] = true
		rest = append(append([]PlanMember(nil), rest[:pick]...), rest[pick+1:]...)
	}
	return out
}

// SHA256 is PlanSHA256: "apply-plan/1" over the canonical form.
func (p ApplyPlan) SHA256() string { return domainDigest(ApplyPlanVersion, p.Canonical()) }

// Validate checks the structure of a plan (after canonicalization).
func (p ApplyPlan) Validate() error {
	if p.Version != ApplyPlanVersion {
		return invalid("apply plan: version %q", p.Version)
	}
	switch p.Kind {
	case PlanItem, PlanGroup, PlanReplacement:
	default:
		return invalid("apply plan: kind %q", p.Kind)
	}
	if p.SpaceID == "" || p.Principal == "" || !isHex64(p.ConfigID) {
		return invalid("apply plan: space, principal and config id are required")
	}
	c := p.Canonical()
	owner := map[WorkEpoch]bool{}
	for i, o := range c.Outputs {
		if err := (WorkEpoch{o.WorkKey, o.Epoch}).Validate(); err != nil {
			return err
		}
		if !isHex64(o.OutputSHA256) {
			return invalid("apply plan: output %d has no output sha", i)
		}
		if owner[WorkEpoch{o.WorkKey, o.Epoch}] {
			return invalid("apply plan: duplicate output %d", i)
		}
		owner[WorkEpoch{o.WorkKey, o.Epoch}] = true
	}
	index := map[MemberKey]int{}
	for i, m := range c.Members {
		if err := m.Key.Validate(); err != nil {
			return err
		}
		if m.Key.Kind != MemberWrite {
			return invalid("apply plan: member %d is not a write", i)
		}
		if !owner[WorkEpoch{m.Key.WorkKey, m.Key.Epoch}] {
			return invalid("apply plan: member %d belongs to no plan output", i)
		}
		if _, dup := index[m.Key]; dup {
			return invalid("apply plan: duplicate member key")
		}
		index[m.Key] = i
		if m.Status != PlanStatusActive && m.Status != PlanStatusSuperseded {
			return invalid("apply plan: member status %q", m.Status)
		}
		w := m.Write
		if w.ID != "" || w.ExpectedRevision != 0 || w.RequestID != "" || len(w.Supersedes) != 0 || len(w.Acknowledges) != 0 {
			return invalid("apply plan: member write must be symbolic (no id, expected revision, request id, supersedes, acknowledges)")
		}
		if w.Status != m.Status || w.SpaceID != p.SpaceID {
			return invalid("apply plan: member write status or space differs from the plan")
		}
		if err := w.Validate(); err != nil {
			return err
		}
		if len(m.SupersedesKeys) > MaxSupersedes {
			return invalid("apply plan: too many supersedes keys")
		}
	}
	superseded := map[MemberKey]bool{}
	for i, m := range c.Members {
		for _, d := range m.SupersedesKeys {
			j, ok := index[d]
			if !ok || d.WorkKey != m.Key.WorkKey || d.Epoch != m.Key.Epoch || d.Kind != MemberWrite {
				return invalid("apply plan: member %d supersedes a key outside its own work epoch", i)
			}
			if j >= i {
				return invalid("apply plan: member %d supersedes a later member or itself (cycle)", i)
			}
			superseded[d] = true
		}
	}
	for _, m := range c.Members {
		if m.Status == PlanStatusSuperseded && !superseded[m.Key] {
			return invalid("apply plan: born-superseded member without a successor")
		}
	}
	retired := map[MemoryRef]bool{}
	for _, r := range c.Retire {
		if err := validBeliefRef(r.Ref); err != nil {
			return err
		}
		if err := r.Key.Validate(); err != nil {
			return err
		}
		if r.Key.Kind != MemberRetire || r.Key.Local != RetireLocal(r.Ref) || r.ExpectedRevision < r.Ref.Revision {
			return invalid("apply plan: malformed retire entry")
		}
		if retired[r.Ref] {
			return invalid("apply plan: duplicate retire ref")
		}
		retired[r.Ref] = true
	}
	seenSrc := map[string]bool{}
	for _, s := range c.Sources {
		if s.ConversationID == "" || !isHex64(s.SourceDigest) || seenSrc[s.ConversationID] {
			return invalid("apply plan: malformed or duplicate source")
		}
		seenSrc[s.ConversationID] = true
	}
	uninstalled := map[WorkEpoch]bool{}
	for _, u := range c.Uninstall {
		if err := u.WorkEpoch().Validate(); err != nil {
			return err
		}
		if !seenSrc[u.ConversationID] || u.WindowKey == "" || owner[u.WorkEpoch()] || uninstalled[u.WorkEpoch()] {
			return invalid("apply plan: malformed, duplicate or unsourced uninstall")
		}
		if !isHex64(u.ConfigID) || u.WorkKey != WorkKey(c.SpaceID, c.Principal, u.ConversationID, WindowKey(u.WindowKey), ConfigID(u.ConfigID)) {
			return invalid("apply plan: uninstall needs the old config id and its work key does not belong to its conversation and window")
		}
		for o := range owner {
			if o.WorkKey == u.WorkKey {
				return invalid("apply plan: a work cannot be both installed and uninstalled by one plan")
			}
		}
		uninstalled[u.WorkEpoch()] = true
	}
	switch p.Kind {
	case PlanItem, PlanGroup:
		if len(c.Uninstall) != 0 {
			return invalid("apply plan: item and group plans uninstall nothing")
		}
		if len(c.Retire) != 0 || p.OwnershipVersion != 0 || p.SetID != "" {
			return invalid("apply plan: item and group plans carry no retire, ownership version or set id")
		}
		if len(c.Outputs) != 1 || len(c.Members) == 0 {
			return invalid("apply plan: item and group plans consume one output and write at least one member")
		}
		if p.Kind == PlanItem && (len(c.Members) != 1 || len(c.Members[0].SupersedesKeys) != 0) {
			return invalid("apply plan: an item plan is exactly one independent write")
		}
		if p.Kind == PlanGroup && len(c.Members) < 2 {
			return invalid("apply plan: a group plan has at least two members")
		}
	case PlanReplacement:
		if len(c.Outputs) == 0 && len(c.Retire) == 0 && len(c.Uninstall) == 0 {
			return invalid("apply plan: a replacement without outputs must retire or uninstall something")
		}
		if p.OwnershipVersion < 0 || p.SetID != ComputeSetID(c.Outputs, c.Retire, c.Uninstall...) {
			return invalid("apply plan: set id does not match outputs and retire")
		}
		if len(c.Sources) == 0 {
			return invalid("apply plan: a replacement needs its sources")
		}
	}
	if len(c.Members)+len(c.Retire) > MaxReplacementWrites {
		return invalid("apply plan: more than %d canonical writes", MaxReplacementWrites)
	}
	return nil
}

type applyIDInput struct {
	PlanSHA256 string `json:"plan_sha256"`
}

// ApplyID is sha256("extraction-apply/2" || PlanSHA256): epoch, outputs, retire and sources
// are already inside the plan; no derived ID can reach the plan, so there is no cycle.
func ApplyID(p ApplyPlan) string { return domainDigest("extraction-apply/2", applyIDInput{p.SHA256()}) }

type requestIDInput struct {
	ApplyID string    `json:"apply_id"`
	Key     MemberKey `json:"key"`
}

// RequestID is "xa2:" + sha256("extraction-request/2", applyID, key): 68 bytes <= 256.
func RequestID(applyID string, k MemberKey) string {
	return "xa2:" + domainDigest("extraction-request/2", requestIDInput{applyID, k})
}

// Materialize turns a plan into the BeliefWrites a service would store, in plan order, with
// RequestID from the ApplyID. Supersedes refs of born-superseded groups are filled by the
// service inside the transaction (they need the refs of earlier members); here they stay empty.
func (p ApplyPlan) Materialize() ([]BeliefWrite, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	c := p.Canonical()
	id := ApplyID(c)
	out := make([]BeliefWrite, 0, len(c.Members))
	for _, m := range c.Members {
		w := m.Write
		w.RequestID = RequestID(id, m.Key)
		out = append(out, w)
	}
	return out, nil
}

// ApplyFence is the execution ownership of one persisted apply; monotonic per apply/set.
type ApplyFence struct {
	ApplyID  string `json:"apply_id"`
	ClaimSeq int64  `json:"claim_seq"`
}

// WorkFence records dispatch ownership of one output for audit only; it is in no plan, apply
// ID or guard.
type WorkFence struct {
	WorkKey  string `json:"work_key"`
	Epoch    int64  `json:"epoch"`
	ClaimSeq int64  `json:"claim_seq"`
}

type workFencesInput struct {
	Fences []WorkFence `json:"fences"`
}

// WorkFencesSHA256 hashes a sorted fence list under "apply-work-fences/1". The caller passes
// the list sorted by (WorkKey, Epoch); CheckWorkFences verifies order and coverage.
func WorkFencesSHA256(fs []WorkFence) string {
	return domainDigest("apply-work-fences/1", workFencesInput{nz(fs)})
}

// CheckWorkFences verifies that fs is sorted by (WorkKey, Epoch) and covers outputs exactly
// once each.
func CheckWorkFences(fs []WorkFence, outputs []PlanOutput) error {
	if len(fs) != len(outputs) {
		return invalid("work fences: %d fences for %d outputs", len(fs), len(outputs))
	}
	want := map[WorkEpoch]bool{}
	for _, o := range outputs {
		want[WorkEpoch{o.WorkKey, o.Epoch}] = true
	}
	for i, f := range fs {
		if i > 0 {
			p := fs[i-1]
			if p.WorkKey > f.WorkKey || p.WorkKey == f.WorkKey && p.Epoch >= f.Epoch {
				return invalid("work fences: not strictly sorted by (work key, epoch)")
			}
		}
		if f.ClaimSeq < 1 || !want[WorkEpoch{f.WorkKey, f.Epoch}] {
			return invalid("work fences: fence %d covers no output or has no claim", i)
		}
		delete(want, WorkEpoch{f.WorkKey, f.Epoch})
	}
	return nil
}

// ApplyRecord is the durable intent of one apply, written before GuardedApplier is called.
type ApplyRecord struct {
	ApplyID, PlanSHA256, PlanArtifact string
	Principal, JobID                  string
	Kind                              string
	Guard                             ApplyGuard
	GuardSHA256, SetGuardSHA256       string
	WorkFences                        []WorkFence // sorted audit list
	WorkFencesSHA256                  string
	State                             string // intended|committed|stale|rejected|commit_unknown
	Outcome                           string // applied|empty_applied (commit marker)
	Reason                            ReasonCode
}

// ApplyOutcome is recorded after ApplyGuarded.
type ApplyOutcome struct {
	State   string
	Outcome string
	Reason  ReasonCode
}

// MemberReceipt pairs a plan member with the canonical write receipt.
type MemberReceipt struct {
	Key MemberKey
	BeliefReceipt
}

// GuardedApplyResult is the result of ApplyGuarded.
type GuardedApplyResult struct {
	Receipts []MemberReceipt
	Retired  []MemberReceipt
	Outcome  string // applied | empty_applied
	Replayed bool
}

// CanonicalJSON is the UTF-8 form that PlanSHA256 hashes (after its domain tag).
func (p ApplyPlan) CanonicalJSON() []byte { return canonicalJSON(p.Canonical()) }
