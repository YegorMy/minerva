package extraction

import (
	"math"
	"sort"

	"aluna/minerva/model"
)

// WindowAction says what the job layer does next for a window that has no installed result.
type WindowAction string

const (
	ActionDispatch   WindowAction = "dispatch"    // no selected output: call the model
	ActionSeed       WindowAction = "seed"        // reactivation: new epoch seeded from the proven output, no model call
	ActionRemap      WindowAction = "remap"       // selected output, mapping not finished
	ActionApplySaved WindowAction = "apply_saved" // mapped: intent, ClaimApply, apply; no model call
)

// Dispositions.
const (
	ModeIndependent = "independent" // no Retired/Reactivate: Fresh windows apply on their own
	ModeReplacement = "replacement" // a complete, unblocked ReplacementSet: one guarded transaction
	ModeHeld        = "held"
)

// FreshWindow has no installed result (a saved selected/mapped output does not exclude it).
type FreshWindow struct {
	WorkKey   string
	WindowKey model.WindowKey
	Ordinal   int
	Action    WindowAction
}

// RetiredWindow is an installed window whose WorkKey is gone from the new manifest.
type RetiredWindow struct {
	WorkKey   string
	WindowKey string
	Epoch     int64
	Items     int
	Protected bool
	ConfigID  string // configuration of the retired installation, from ownership (may be empty)
}

// ReactivateWindow is an archived window with a proven, technical archival by a replacement.
type ReactivateWindow struct {
	WorkKey   string
	WindowKey model.WindowKey
	Action    WindowAction
	Proof     model.ReactivationProof
}

type reactStage int

const (
	stageUnproven reactStage = iota
	stageSeed                // proof is valid and no new epoch was seeded from it yet
	stageSeeded              // a later epoch of this WorkKey is verifiably seeded from the proof
)

// reactivationStage decides how far a reactivation has come. The proof must be a proven one
// of this very WorkKey. The view is the archived epoch itself (Epoch <= SeedFrom.Epoch) until
// a new epoch exists; a later epoch counts as seeded only with a matching SeededFrom link
// (same WorkEpoch and output digest as the proof) and a usable current Output: stale,
// discarded, failed, unknown or cancelled current output is never released (hold, not apply;
// an old output never gets a new guard automatically). Anything else is unproven.
func reactivationStage(wk string, v model.WorkView) reactStage {
	pr := v.Reactivation
	if pr == nil || !pr.Proven() || pr.SeedFrom.WorkKey != wk {
		return stageUnproven
	}
	switch {
	case v.Epoch <= pr.SeedFrom.Epoch:
		return stageSeed
	case v.Output == model.WorkStale || v.Output == model.WorkDiscarded || v.Output == model.WorkFailed ||
		v.Output == model.WorkUnknown || v.Output == model.WorkCancelled:
		return stageUnproven // a historical proof does not authorize an already-invalid current epoch
	case v.SeededFrom != nil && *v.SeededFrom == pr.SeedFrom && v.SeededOutputSHA256 == pr.OutputSHA256:
		return stageSeeded
	}
	return stageUnproven
}

// WindowHold is a window-level state that is neither Fresh, Kept nor Reactivate.
type WindowHold struct {
	WorkKey string
	Reason  model.ReasonCode
}

// Disposition is the pure planning result for one conversation.
type Disposition struct {
	Mode     string
	Held     model.ReasonCode // set-level reason when Mode==held
	Terminal model.ReasonCode // source_gone|source_tombstoned after authoritative confirmation

	Kept       []string
	Retired    []RetiredWindow
	Reactivate []ReactivateWindow
	Fresh      []FreshWindow
	Holds      []WindowHold

	// OrphanedActive lists installed windows that stay active because no replacement was
	// formed (or they were already orphaned). AppliedSource must not advance over them.
	OrphanedActive []string

	// Replacement accounting: canonical writes (new members + Retire) and bytes.
	Writes     int
	Bytes      int64
	BytesKnown bool
}

// BlocksApplied reports whether AppliedSource must stay where it is: any hole or pending
// work remains in this plan.
func (d Disposition) BlocksApplied() bool {
	return d.Mode == ModeHeld || len(d.OrphanedActive) > 0 || len(d.Holds) > 0 || len(d.Fresh) > 0 || len(d.Reactivate) > 0 || len(d.Retired) > 0
}

// Option adjusts PlanReplacement.
type Option func(*planOptions)

type planOptions struct {
	policyEnabled bool
	source        model.ReadStatus
}

// WithReplacementPolicy enables destructive replacement (default off: held_policy_disabled).
func WithReplacementPolicy(enabled bool) Option {
	return func(o *planOptions) { o.policyEnabled = enabled }
}

// WithSourceStatus sets the read status of the source (default ok). denied and unavailable
// hold everything and are never destructive; gone and tombstoned (authoritative) make the
// new window set empty so installed windows become Retired.
func WithSourceStatus(s model.ReadStatus) Option { return func(o *planOptions) { o.source = s } }

// PlanReplacement is the pure RFC-014 §4.3 classification and set policy. Windows are
// matched by WorkKey (which includes the ConfigID and principal), never by WindowKey or
// ordinal. work is keyed by WorkKey; a missing entry is the zero WorkView (nothing known).
// Install state comes from the work view; an empty view Install falls back to the ownership
// manifest (both are read from the same installation marker).
//
// Order of set-level holds, first match wins: source denied/unconfirmed (everything),
// protected owned, unproven reactivation or incomplete installation, policy disabled,
// incomplete (no selected/mapped output), mapping failures, forced-candidate group,
// too large (more than 512 writes, more than 8 MiB, or unknown size).
func PlanReplacement(old model.OwnershipManifest, new model.SourceManifest, cfg model.ConfigID, space, principal string, work map[string]model.WorkView, opts ...Option) Disposition {
	var o planOptions
	o.source = model.ReadOK
	for _, f := range opts {
		f(&o)
	}
	d := Disposition{Mode: ModeIndependent, BytesKnown: true}
	switch o.source {
	case model.ReadDenied:
		return held(d, model.ReasonHeldSourceDenied)
	case model.ReadUnavailable:
		return held(d, model.ReasonHeldSourceUnconfirmed)
	case model.ReadGone:
		d.Terminal = model.ReasonSourceGone
	case model.ReadTombstoned:
		d.Terminal = model.ReasonSourceTombstoned
	}
	windows := new.Windows
	if d.Terminal != "" {
		windows = nil
	}

	oldBy := make(map[string]model.OwnedWindow, len(old.Windows))
	for _, w := range old.Windows {
		oldBy[w.WorkKey] = w
	}
	inNew := make(map[string]bool, len(windows))
	views := map[string]model.WorkView{} // views of every window that is part of the potential set

	for _, w := range windows {
		wk := model.WorkKey(space, principal, new.ConversationID, w.Key, cfg)
		inNew[wk] = true
		v := work[wk]
		ow, haveOld := oldBy[wk]
		install, complete := v.Install, v.Complete
		if install == "" && haveOld { // the installation marker in the ownership manifest is the installed truth
			install, complete = ow.Install, ow.Complete
		}
		fresh := func(action WindowAction) {
			d.Fresh = append(d.Fresh, FreshWindow{WorkKey: wk, WindowKey: w.Key, Ordinal: w.Ordinal, Action: action})
			views[wk] = v
		}
		action := func(seed bool) WindowAction {
			switch {
			case !v.Selected && seed:
				return ActionSeed
			case !v.Selected:
				return ActionDispatch
			case !v.Mapped:
				return ActionRemap
			}
			return ActionApplySaved
		}
		hold := func(r model.ReasonCode) { d.Holds = append(d.Holds, WindowHold{WorkKey: wk, Reason: r}) }
		switch {
		case install == "":
			fresh(action(false))
		case install == model.InstallActive && complete:
			d.Kept = append(d.Kept, wk)
		case install == model.InstallActive:
			hold(model.ReasonHeldInstallationIncomplete)
		case install == model.InstallArchived:
			switch reactivationStage(wk, v) {
			case stageSeed:
				// The committed epoch of the proof is archived; its Selected/Mapped/Output say
				// nothing about a new epoch. Seed first; never replay the old epoch's receipts.
				sv := v
				sv.Selected, sv.Mapped, sv.Writes, sv.MappingFailures, sv.AllRejected, sv.GroupForcedCandidate = false, false, 0, 0, false, false
				d.Reactivate = append(d.Reactivate, ReactivateWindow{WorkKey: wk, WindowKey: w.Key, Action: ActionSeed, Proof: *v.Reactivation})
				views[wk] = sv
			case stageSeeded:
				d.Reactivate = append(d.Reactivate, ReactivateWindow{WorkKey: wk, WindowKey: w.Key, Action: action(false), Proof: *v.Reactivation})
				views[wk] = v
			default:
				hold(model.ReasonHeldReactivationUnproven)
			}
		case install == model.InstallProtectedPartial || install == model.InstallProtected || install == model.InstallMoved || install == model.InstallQuarantined:
			hold(model.ReasonHeldProtectedOwned)
		case install == model.InstallOrphaned:
			hold(model.ReasonHeldReactivationUnproven)
		default:
			hold(model.ReasonHeldInstallationIncomplete)
		}
	}

	retireItems := 0
	for _, ow := range old.Windows {
		if inNew[ow.WorkKey] {
			continue
		}
		// Same precedence as for windows of the new manifest: a current WorkView installation
		// state wins over the ownership snapshot. A snapshot that says protected while the
		// view says otherwise cannot be reconciled safely: hold as incomplete (stale).
		v := work[ow.WorkKey]
		install, complete := ow.Install, ow.Complete
		if v.Install != "" {
			install, complete = v.Install, v.Complete
			if ow.Protected() && !protectedState(v.Install) {
				d.Holds = append(d.Holds, WindowHold{WorkKey: ow.WorkKey, Reason: model.ReasonHeldInstallationIncomplete})
				continue
			}
		}
		// An uninstall must name the old configuration (its WorkKey is recomputed from it).
		// A retired window without a valid ConfigID is never retired: hold as incomplete.
		// Holding only the window would drop it from Retired and could leave the new
		// generation as an independent apply next to the still-active old one: less
		// information must never grant more write authority, so the whole plan is held.
		if (install == model.InstallActive || protectedState(install)) && !validConfigID(ow.ConfigID) {
			d.Holds = append(d.Holds, WindowHold{WorkKey: ow.WorkKey, Reason: model.ReasonHeldInstallationIncomplete})
			return held(d, model.ReasonHeldInstallationIncomplete)
		}
		switch {
		case install == model.InstallActive && complete:
			d.Retired = append(d.Retired, RetiredWindow{WorkKey: ow.WorkKey, WindowKey: ow.WindowKey, Epoch: ow.Epoch, Items: len(ow.Items), ConfigID: ow.ConfigID})
			retireItems += len(ow.Items)
			views[ow.WorkKey] = v
		case install == model.InstallActive: // installed, but not completely: never retired half-way
			d.Holds = append(d.Holds, WindowHold{WorkKey: ow.WorkKey, Reason: model.ReasonHeldInstallationIncomplete})
		case protectedState(install):
			d.Retired = append(d.Retired, RetiredWindow{WorkKey: ow.WorkKey, WindowKey: ow.WindowKey, Epoch: ow.Epoch, Items: len(ow.Items), Protected: true, ConfigID: ow.ConfigID})
			retireItems += len(ow.Items)
			views[ow.WorkKey] = v
		case install == model.InstallOrphaned:
			d.OrphanedActive = append(d.OrphanedActive, ow.WorkKey)
		}
	}

	// Independent path: nothing is replaced, windows stand on their own.
	if len(d.Retired) == 0 && len(d.Reactivate) == 0 {
		d.Fresh = independentFresh(d.Fresh, work, &d)
		return d
	}

	// A ReplacementSet exists: Retired + Reactivate + every window outside Kept.
	d.Mode = ModeReplacement
	retiredKeys := make([]string, 0, len(d.Retired))
	for _, r := range d.Retired {
		retiredKeys = append(retiredKeys, r.WorkKey)
	}
	reason := setHold(&d, o, views, retireItems)
	if reason != "" {
		d.Mode, d.Held = ModeHeld, reason
		d.OrphanedActive = append(d.OrphanedActive, retiredKeys...)
		sort.Strings(d.OrphanedActive)
	}
	return d
}

func validConfigID(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func protectedState(install string) bool {
	return model.OwnedWindow{Install: install}.Protected()
}

// Uninstalls returns the canonical uninstall entries for the Retired windows of d, one per
// installation (empty ones included), ready for NewApplyPlan.
func (d Disposition) Uninstalls(conversationID string) []model.PlanUninstall {
	out := make([]model.PlanUninstall, 0, len(d.Retired))
	for _, r := range d.Retired {
		out = append(out, model.PlanUninstall{ConversationID: conversationID, WindowKey: r.WindowKey, WorkKey: r.WorkKey, Epoch: r.Epoch, ConfigID: r.ConfigID})
	}
	return out
}

func held(d Disposition, r model.ReasonCode) Disposition {
	d.Mode, d.Held = ModeHeld, r
	return d
}

// independentFresh splits off windows whose saved output was rejected as a whole: they are
// holes (all_items_rejected), not applicable work.
func independentFresh(fresh []FreshWindow, work map[string]model.WorkView, d *Disposition) []FreshWindow {
	var out []FreshWindow
	for _, f := range fresh {
		if v := work[f.WorkKey]; f.Action == ActionApplySaved && v.AllRejected {
			d.Holds = append(d.Holds, WindowHold{WorkKey: f.WorkKey, Reason: model.ReasonAllItemsRejected})
			continue
		}
		out = append(out, f)
	}
	return out
}

// setHold computes the set-level hold for a formed ReplacementSet and its accounting.
func setHold(d *Disposition, o planOptions, work map[string]model.WorkView, retireItems int) model.ReasonCode {
	holdOf := func(r model.ReasonCode) bool {
		for _, h := range d.Holds {
			if h.Reason == r {
				return true
			}
		}
		return false
	}
	for _, r := range d.Retired {
		if r.Protected {
			return model.ReasonHeldProtectedOwned
		}
	}
	if holdOf(model.ReasonHeldProtectedOwned) {
		return model.ReasonHeldProtectedOwned
	}
	for _, r := range []model.ReasonCode{model.ReasonHeldReactivationUnproven, model.ReasonHeldInstallationIncomplete} {
		if holdOf(r) {
			return r
		}
	}
	if !o.policyEnabled {
		return model.ReasonHeldPolicyDisabled
	}
	var inSet []string
	for _, f := range d.Fresh {
		inSet = append(inSet, f.WorkKey)
	}
	for _, r := range d.Reactivate {
		inSet = append(inSet, r.WorkKey)
	}
	for _, wk := range inSet {
		if v := work[wk]; !v.Selected || !v.Mapped {
			return model.ReasonHeldReplacementIncomplete
		}
	}
	for _, wk := range inSet {
		if v := work[wk]; v.MappingFailures > 0 || v.AllRejected {
			return model.ReasonHeldMappingFailures
		}
	}
	for _, wk := range inSet {
		if work[wk].GroupForcedCandidate {
			return model.ReasonHeldGroupForcedCandidate
		}
	}
	d.Writes = retireItems
	addBytes := func(v model.WorkView) {
		if !v.SizeKnown || v.SizeBytes < 0 { // negative is as unknown as unset
			d.BytesKnown = false
			return
		}
		d.Bytes = satAdd(d.Bytes, v.SizeBytes)
	}
	for _, wk := range inSet {
		v := work[wk]
		if v.Writes < 0 || v.Writes > math.MaxInt32 { // implausible counts never shrink the bound
			d.Writes = model.MaxReplacementWrites + 1
		} else if d.Writes <= model.MaxReplacementWrites {
			d.Writes += v.Writes
		}
		addBytes(v)
	}
	for _, r := range d.Retired {
		addBytes(work[r.WorkKey])
	}
	if d.Writes > model.MaxReplacementWrites || !d.BytesKnown || d.Bytes > model.MaxReplacementBytes {
		return model.ReasonHeldTooLarge
	}
	return ""
}

// satAdd adds non-negative values and saturates at MaxInt64 instead of wrapping; a negative
// operand saturates too (it is never allowed to lower a bound).
func satAdd(a, b int64) int64 {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// ReplacementBytes is the bound-of-the-apply-operation metric: UTF-8 bytes of the canonical
// ApplyPlan plus the canonical ApplyGuard plus fully materialized Retire write bodies not
// already contained in the plan. The sum saturates at MaxInt64; negative bodies saturate.
func ReplacementBytes(plan model.ApplyPlan, guard model.ApplyGuard, retireBodies []int64) int64 {
	n := satAdd(int64(len(plan.CanonicalJSON())), int64(len(guard.CanonicalJSON())))
	for _, b := range retireBodies {
		n = satAdd(n, b)
	}
	return n
}

// CheckReplacementLimits applies the 512-writes and 8 MiB bounds (version apply-policy/1) to a
// built plan. retireBodies must cover every plan Retire exactly, positionally in the plan's
// canonical Retire order (sorted by ref), with the materialized body size in UTF-8 bytes.
// Missing or extra coverage, negative (unknown) or individually over-limit entries fail closed.
func CheckReplacementLimits(plan model.ApplyPlan, guard model.ApplyGuard, retireBodies []int64) model.ReasonCode {
	if len(retireBodies) != len(plan.Retire) {
		return model.ReasonHeldTooLarge
	}
	for _, b := range retireBodies {
		if b < 0 || b > model.MaxReplacementBytes {
			return model.ReasonHeldTooLarge
		}
	}
	if len(plan.Members)+len(plan.Retire) > model.MaxReplacementWrites || ReplacementBytes(plan, guard, retireBodies) > model.MaxReplacementBytes {
		return model.ReasonHeldTooLarge
	}
	return ""
}

// NewApplyPlan fills Version and, for a replacement, SetID, and validates the result.
func NewApplyPlan(kind, space, principal, cfg string, outputs []model.PlanOutput, members []model.PlanMember, retire []model.PlanRetire, sources []model.PlanSource, ownershipVersion int64, uninstall ...model.PlanUninstall) (model.ApplyPlan, error) {
	p := model.ApplyPlan{Version: model.ApplyPlanVersion, Kind: kind, SpaceID: space, Principal: principal, ConfigID: cfg,
		Outputs: outputs, Members: members, Retire: retire, Uninstall: uninstall, Sources: sources, OwnershipVersion: ownershipVersion}
	if kind == model.PlanReplacement {
		p.SetID = model.ComputeSetID(outputs, retire, uninstall...)
	}
	if err := p.Validate(); err != nil {
		return model.ApplyPlan{}, err
	}
	return p, nil
}

// SplitUnits groups members into independent apply units: a connected component of
// SupersedesKeys is one group (atomic), anything else is a single item. Units keep member
// order and are ordered by their first member.
func SplitUnits(members []model.PlanMember) [][]model.PlanMember {
	idx := make(map[model.MemberKey]int, len(members))
	for i, m := range members {
		idx[m.Key] = i
	}
	parent := make([]int, len(members))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	for i, m := range members {
		for _, k := range m.SupersedesKeys {
			if j, ok := idx[k]; ok {
				if a, b := find(i), find(j); a != b {
					if a < b {
						parent[b] = a
					} else {
						parent[a] = b
					}
				}
			}
		}
	}
	order := []int{}
	groups := map[int][]model.PlanMember{}
	for i, m := range members {
		r := find(i)
		if _, ok := groups[r]; !ok {
			order = append(order, r)
		}
		groups[r] = append(groups[r], m)
	}
	out := make([][]model.PlanMember, 0, len(order))
	for _, r := range order {
		out = append(out, groups[r])
	}
	return out
}
