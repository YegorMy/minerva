package model

// RFC-014 P2.3a: types of the first apply/install slice (static: first installation and resume).
// Additive to extraction.go. The storage seam is storage.ApplyStore.

// Apply states of a persisted intent (extraction_applies.state).
const (
	ApplyIntended      = "intended"
	ApplyCommitted     = "committed"
	ApplyStaleState    = "stale"
	ApplyRejected      = "rejected"
	ApplyCommitUnknown = "commit_unknown"
)

// ApplyIntent is the whole caller input of RecordApplyIntent. IDs, hashes and the record are
// derived by storage; WorkFences are audit only (they are in no plan, apply ID or guard).
type ApplyIntent struct {
	JobID      string
	Plan       ApplyPlan
	Guard      ApplyGuard
	WorkFences []WorkFence
}

// ApplyUnit is one independently applicable part of a mapped window: one item, one connected
// supersedes group, or the single member-less unit of a valid empty window.
type ApplyUnit struct {
	Ix      int
	UnitID  string
	Members []PlanMember
}

// SplitUnits groups members into independent apply units: a connected component of
// SupersedesKeys is one group (atomic), anything else is a single item. Units keep member
// order and are ordered by their first member. It is a pure helper shared by the executor and
// storage (storage must not import the extraction package).
func SplitUnits(members []PlanMember) [][]PlanMember {
	idx := make(map[MemberKey]int, len(members))
	for i, m := range members {
		idx[m.Key] = i
	}
	parent := make([]int, len(members))
	for i := range parent {
		parent[i] = i
	}
	find := func(i int) int {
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
	groups := map[int][]PlanMember{}
	for i, m := range members {
		r := find(i)
		if _, ok := groups[r]; !ok {
			order = append(order, r)
		}
		groups[r] = append(groups[r], m)
	}
	out := make([][]PlanMember, 0, len(order))
	for _, r := range order {
		out = append(out, groups[r])
	}
	return out
}

type unitIDInput struct {
	WorkKey      string      `json:"work_key"`
	Epoch        int64       `json:"epoch"`
	OutputSHA256 string      `json:"output_sha256"`
	Ix           int         `json:"ix"`
	Members      []MemberKey `json:"members"`
}

// LayoutMembers is the deterministic unit layout of one mapped output: outcome "empty" is one
// unit without members, "mapped" is SplitUnits of the accepted members, "all_rejected" (or an
// inconsistent outcome/members pair, or a member of another work epoch) is ErrInvalid. Pure.
// UnitID is the "apply-unit/1" digest of the output, index and member keys.
func LayoutMembers(we WorkEpoch, outputSHA, outcome string, members []PlanMember) ([]ApplyUnit, error) {
	if err := we.Validate(); err != nil {
		return nil, err
	}
	if !isHex64(outputSHA) {
		return nil, invalid("layout: need the selected output sha")
	}
	for _, m := range members {
		if m.Key.WorkKey != we.WorkKey || m.Key.Epoch != we.Epoch {
			return nil, invalid("layout: member of another work epoch")
		}
	}
	id := func(ix int, ms []PlanMember) string {
		keys := make([]MemberKey, len(ms))
		for i, m := range ms {
			keys[i] = m.Key
		}
		return domainDigest("apply-unit/1", unitIDInput{we.WorkKey, we.Epoch, outputSHA, ix, keys})
	}
	switch outcome {
	case "empty":
		if len(members) != 0 {
			return nil, invalid("layout: an empty output has no members")
		}
		return []ApplyUnit{{Ix: 0, UnitID: id(0, nil)}}, nil
	case "mapped":
		if len(members) == 0 {
			return nil, invalid("layout: a mapped output needs members")
		}
		var out []ApplyUnit
		for i, u := range SplitUnits(members) {
			out = append(out, ApplyUnit{Ix: i, UnitID: id(i, u), Members: u})
		}
		return out, nil
	}
	return nil, invalid("layout: outcome %q has no apply units", outcome)
}

// WindowInstall is the authorized read of the installation of one (WorkKey, Epoch).
type WindowInstall struct {
	WorkEpoch
	Install, Outcome string
	Complete         bool
	Units            []UnitState
}

// UnitState is one planned unit of a window and the apply bound to it.
type UnitState struct {
	Ix             int
	ApplyID, State string
}

// LayoutUnits is LayoutMembers over a decoded mapping body: the shared, pure layout used by the
// executor and by storage. all_rejected is ErrInvalid; an empty body is one unit without members.
func LayoutUnits(we WorkEpoch, outputSHA string, b MappingBody) ([]ApplyUnit, error) {
	if _, err := b.Meta(); err != nil {
		return nil, err
	}
	ms := make([]PlanMember, len(b.Members))
	for i, m := range b.Members {
		ms[i] = m.Member
	}
	return LayoutMembers(we, outputSHA, b.Outcome, ms)
}
