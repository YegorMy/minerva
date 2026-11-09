package pilotrun

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"aluna/minerva/experiments/longmemeval/pilot"
	runnerconfig "aluna/minerva/runner/config"
)

// Files of a judge v2 run root. The manifest and the snapshot are immutable once written; the
// input record names the parent run config; the preflight receipt is the gate of the live run.
const (
	V2ManifestFile  = "JUDGE-V2-MANIFEST.json"
	V2SnapshotFile  = "judge-v2-snapshot.json"
	V2InputFile     = "judge-v2-input.json"
	V2PreflightFile = "PREFLIGHT-judge-v2.json"
	V2InputSchema   = "lme-judge-v2-input/1"
	V2ReceiptSchema = "lme-judge-v2-preflight/1"
)

// V2Input records where the parent evidence comes from. Paths are absolute; the config hash makes a
// later change of the config (and so of any pinned path) a refusal.
type V2Input struct {
	Schema       string `json:"schema"`
	Config       string `json:"config"`
	ConfigSHA256 string `json:"config_sha256"`
	ParentRoot   string `json:"parent_run_root"`
}

// V2Receipt is the preflight receipt. A live run requires one that matches the current manifest,
// snapshot, identity and build, and still re-runs the whole preflight itself.
type V2Receipt struct {
	Schema         string `json:"schema"`
	ManifestSHA256 string `json:"manifest_sha256"`
	SnapshotSHA256 string `json:"snapshot_sha256"`
	IdentitySHA256 string `json:"identity_sha256"`
	BinarySHA256   string `json:"binary_sha256"`
}

// V2Summary is what preflight prints: counts, hashes and caps only.
type V2Summary struct {
	Scheduled, Eligible, Unrun, OldFailed int
	ManifestSHA, SnapshotSHA, IdentitySHA string
	ParentManifestSHA, ParentReportSHA    string
	Stage, ParentStage, Profile, Model    string
	MaxCalls, Concurrency, MaxAttempts    int
	ParentCalls, V2CallsSoFar             int
}

// ParentReportSHA256 hashes the exact bytes of the finished parent run's report.json.
func (e *Env) ParentReportSHA256() (string, error) {
	b, err := os.ReadFile(filepath.Join(e.RunRoot, "report", "report.json"))
	if err != nil {
		return "", fmt.Errorf("parent report: %w", err)
	}
	return sha(b), nil
}

// NewJudgeV2 derives the manifest and snapshot of a judge v2 run from the finished parent run. It
// reads the parent only and writes nothing. Callers pin the pilot counts with M.ValidatePilot. Backend is the parent's judge backend.
func (e *Env) NewJudgeV2(root string, build pilot.BuildPin) (*JudgeV2, error) {
	if e.Dev {
		return nil, errors.New("judge v2: the parent must be the pilot run, not the dev check")
	}
	rsha, err := e.ParentReportSHA256()
	if err != nil {
		return nil, err
	}
	snap, err := e.BuildV2Snapshot(rsha)
	if err != nil {
		return nil, err
	}
	ssha, err := snap.SHA256()
	if err != nil {
		return nil, err
	}
	prof, err := e.profile(e.M.Judge.ProfileID)
	if err != nil {
		return nil, err
	}
	id, err := JudgeV2IdentitySHA256()
	if err != nil {
		return nil, err
	}
	m := pilot.JudgeV2Manifest{Schema: pilot.JudgeV2ManifestSchema, ParentManifestSHA256: e.ManifestSHA, ParentReportSHA256: rsha, SnapshotSHA256: ssha,
		Scheduled: len(snap.Entries), Eligible: snap.Eligible(), ProfileID: prof.ID, ProfileSHA256: prof.ProfileSHA256, Model: prof.Model, Label: pilot.JudgeLabel,
		PromptSetSHA256: PromptSetV2SHA256(), InputTemplateSHA256: InputTemplateV2SHA256(), SchemaSHA256: JudgeV2SchemaSHA256(), ParserID: JudgeV2ParserID,
		EnvelopeID: pilot.JudgeV2EnvelopeID, GoldFormatID: pilot.GoldFormatID, RetryPolicyID: pilot.JudgeV2RetryPolicyID, IdentitySHA256: id,
		Stage: pilot.JudgeV2Stage, ParentStage: e.stageJudge(), Concurrency: pilot.JudgeV2MaxConcurrency, MaxAttempts: pilot.JudgeMaxAttempts,
		MaxCalls: pilot.JudgeV2MaxCalls, TimeoutSeconds: e.M.Retry.TimeoutSeconds, Build: build}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &JudgeV2{Parent: e, Root: root, M: m, Snap: snap, ParentReportSHA: rsha, Backend: e.Backends[prof.ID], Backoff: e.Backoff}, nil
}

func marshalV2(v any) []byte {
	b, _ := json.MarshalIndent(v, "", " ")
	return append(b, '\n')
}

// writeOnce writes a new file, or accepts an existing one with identical bytes. Different bytes
// are a refusal: the file is immutable.
func writeOnce(path string, b []byte) error {
	old, err := os.ReadFile(path)
	switch {
	case os.IsNotExist(err):
		return writeReplace(path, b)
	case err != nil:
		return err
	case !bytes.Equal(old, b):
		return fmt.Errorf("judge v2: %s already exists with different content (a revised judge needs a new root)", filepath.Base(path))
	}
	return nil
}

// WriteRoot writes the immutable manifest, snapshot and input record into the root. It refuses a
// root that is already bound to a different manifest, snapshot or input, or that is a pilot root.
func (v *JudgeV2) WriteRoot(in V2Input) error {
	for _, f := range []string{"RUN-pilot.json", "RUN-dev.json"} {
		if _, err := os.Stat(filepath.Join(v.Root, f)); err == nil {
			return errors.New("judge v2: the root is a pilot run root")
		}
	}
	msha, err := v.M.SHA256()
	if err != nil {
		return err
	}
	if b, err := os.ReadFile(filepath.Join(v.Root, "RUN-judge-v2.json")); err == nil {
		var d v2Descriptor
		if json.Unmarshal(b, &d) != nil || d.ManifestSHA != msha {
			return errors.New("judge v2: the root is already bound to a different manifest")
		}
	}
	in.Schema = V2InputSchema
	for _, f := range []struct {
		name string
		val  any
	}{{V2ManifestFile, v.M}, {V2SnapshotFile, v.Snap}, {V2InputFile, in}} {
		if err := writeOnce(filepath.Join(v.Root, f.name), marshalV2(f.val)); err != nil {
			return err
		}
	}
	return nil
}

func readStrict(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return nil
}

// ReadV2Input reads the input record of a v2 root.
func ReadV2Input(root string) (V2Input, error) {
	var in V2Input
	if err := readStrict(filepath.Join(root, V2InputFile), &in); err != nil {
		return in, err
	}
	if in.Schema != V2InputSchema || in.Config == "" || in.ConfigSHA256 == "" {
		return in, errors.New("judge v2: bad input record")
	}
	return in, nil
}

// LoadJudgeV2 reads the stored manifest and snapshot of a root and joins them with the parent
// environment loaded from the recorded config. Nothing is verified here; Preflight does that.
func LoadJudgeV2(parent *Env, root string) (*JudgeV2, error) {
	v := &JudgeV2{Parent: parent, Root: root, Backoff: parent.Backoff}
	if err := readStrict(filepath.Join(root, V2ManifestFile), &v.M); err != nil {
		return nil, err
	}
	if err := readStrict(filepath.Join(root, V2SnapshotFile), &v.Snap); err != nil {
		return nil, err
	}
	rsha, err := parent.ParentReportSHA256()
	if err != nil {
		return nil, err
	}
	v.ParentReportSHA = rsha
	v.Backend = parent.Backends[v.M.ProfileID] // nil for an offline (no-backend) parent environment
	return v, nil
}

// AttachBackend builds the judge backend, and only that, from the settings bytes the offline
// loader verified against the manifest pin. The live Preflight then binds it to the profile.
func (v *JudgeV2) AttachBackend() error {
	sb := v.Parent.Settings[v.M.ProfileID]
	if len(sb) == 0 {
		return errors.New("judge v2: the judge profile has no verified settings")
	}
	st, err := runnerconfig.Parse(sb)
	if err != nil {
		return err
	}
	be, err := runnerconfig.New(st, runnerconfig.Options{AllowHosted: v.Parent.AllowHosted})
	if err != nil {
		return err
	}
	v.Backend = be
	return nil
}

// PreflightFull runs the complete preflight and a build check (the running binary must be the
// pinned one) and returns the summary. It makes no model call and writes nothing.
func (v *JudgeV2) PreflightFull(running pilot.BuildPin) (V2Summary, error) {
	var s V2Summary
	if running.Dirty || running.SourceRev == "" || running != v.M.Build {
		return s, errors.New("judge v2: the running binary differs from the manifest build pin (build from the committed, clean revision)")
	}
	var items []v2Item
	var msha, ssha string
	var err error
	if v.Backend != nil {
		// the live path: the actual judge backend is bound to the pinned judge profile
		if items, msha, err = v.Preflight(); err == nil {
			ssha, err = v.Snap.SHA256()
		}
	} else {
		// offline: the same evidence proof; the settings bytes of the judge profile are checked
		// without building any backend
		items, msha, ssha, err = v.evidence()
	}
	if err != nil {
		return s, err
	}
	t, err := v.Parent.Ledger.Totals()
	if err != nil {
		return s, fmt.Errorf("judge v2: ledger cannot be read or replayed: %w", err)
	}
	failed := 0
	olds, err := v.Parent.JudgeRecords()
	if err != nil {
		return s, err
	}
	oldBy := map[pilot.CellKey]pilot.JudgeRecord{}
	for _, r := range olds {
		oldBy[r.Key] = r
	}
	for _, it := range items {
		if r, ok := oldBy[it.Entry.Key]; !ok || r.State != pilot.StateOk {
			failed++
		}
	}
	prevCalls := t.SubscriptionStage[v.M.Stage].Calls
	if prevCalls >= v.M.MaxCalls {
		return s, fmt.Errorf("judge v2: the v2 call cap %d is already exhausted in the ledger", v.M.MaxCalls)
	}
	return V2Summary{Scheduled: len(v.Snap.Entries), Eligible: len(items), Unrun: len(v.Snap.Entries) - len(items), OldFailed: failed,
		ManifestSHA: msha, SnapshotSHA: ssha, IdentitySHA: v.M.IdentitySHA256, ParentManifestSHA: v.M.ParentManifestSHA256, ParentReportSHA: v.M.ParentReportSHA256,
		Stage: v.M.Stage, ParentStage: v.M.ParentStage, Profile: v.M.ProfileID, Model: v.M.Model, MaxCalls: v.M.MaxCalls, Concurrency: v.M.Concurrency,
		MaxAttempts: v.M.MaxAttempts, ParentCalls: t.SubscriptionStage[v.M.ParentStage].Calls, V2CallsSoFar: prevCalls}, nil
}

// WriteReceipt records a passing preflight in the root.
func (v *JudgeV2) WriteReceipt(s V2Summary) error {
	r := V2Receipt{Schema: V2ReceiptSchema, ManifestSHA256: s.ManifestSHA, SnapshotSHA256: s.SnapshotSHA, IdentitySHA256: s.IdentitySHA, BinarySHA256: v.M.Build.BinarySHA256}
	return writeReplace(filepath.Join(v.Root, V2PreflightFile), marshalV2(r))
}

// RequireReceipt refuses unless the root holds a receipt of a passing preflight for exactly this
// manifest, snapshot, identity and binary.
func (v *JudgeV2) RequireReceipt(s V2Summary) error {
	var r V2Receipt
	if err := readStrict(filepath.Join(v.Root, V2PreflightFile), &r); err != nil {
		return errors.New("judge v2: no passing preflight receipt in the root; run \"judge-v2 preflight\" first")
	}
	if r != (V2Receipt{Schema: V2ReceiptSchema, ManifestSHA256: s.ManifestSHA, SnapshotSHA256: s.SnapshotSHA, IdentitySHA256: s.IdentitySHA, BinarySHA256: v.M.Build.BinarySHA256}) {
		return errors.New("judge v2: the preflight receipt does not match this manifest, snapshot, identity and binary; run \"judge-v2 preflight\" again")
	}
	return nil
}
