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
	return nil // P2.3a phase A stub
}

// LayoutMembers is the deterministic unit layout of one mapped output: outcome "empty" is one
// unit without members, "mapped" is SplitUnits of the accepted members, "all_rejected" (or an
// inconsistent outcome/members pair) is ErrInvalid. Pure.
func LayoutMembers(we WorkEpoch, outputSHA, outcome string, members []PlanMember) ([]ApplyUnit, error) {
	return nil, nil // P2.3a phase A stub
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
