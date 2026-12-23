// Package extract runs experiment E1 extraction (W2): it reads an e1-export/1 directory,
// calls the runner once per (segment, replicate) task, admits records and writes the run
// artifacts defined in package artifact.
package extract

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
)

// FreezeSchema is the freeze file format.
const FreezeSchema = "e1-freeze/1"

// Frozen sha256 values of the extraction inputs (e1-opus/FREEZE.sha256). A freeze that pins
// anything else is refused.
const (
	FrozenCommonSHA256      = "d1a4faef88abad7ab1ca4039a8f6d8221bd34af08d8ee5b36ed3373930f69831"
	FrozenPromptASHA256     = "b65035b23fb403ad60a7d16e490c709a02230ab2423856ebb8b2accb870b32ce"
	FrozenPromptBSHA256     = "2ac88b916a46de3427a0f0013dbe9858af0e05c3f1868e4d3ca8c4edd12d44dd"
	FrozenSchemaSHA256      = "a0dee680c9d9a95944920b20e16291a20e11a35a30c4c8b293011d2451d5f2c3"
	FrozenInputFormatSHA256 = "dbfdb6acd6560996495fb84e479ed88eb4121e681b64e8f99d4727ed4849a3c4"
)

// FileRef pins a file by path (relative to the freeze file's directory) and sha256.
type FileRef struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// Prompts pins the system-message parts.
type Prompts struct {
	Common FileRef `json:"common"`
	ArmA   FileRef `json:"arm_a"`
	ArmB   FileRef `json:"arm_b"`
}

// AttemptPolicy bounds attempts per task (unknown and failed attempts count).
type AttemptPolicy struct {
	MaxAttemptsPerTask int `json:"max_attempts_per_task"`
}

// CallLimits are per-call limits.
type CallLimits struct {
	TimeoutMS       int `json:"timeout_ms"`
	MaxOutputTokens int `json:"max_output_tokens"`
}

// Replication lists the replicate ids of one segment; segments not listed get ["r0"].
type Replication struct {
	SegmentID    string   `json:"segment_id"`
	ReplicateIDs []string `json:"replicate_ids"`
}

// Budget sets this run's local cap. LedgerPath decodes historical freezes only.
type Budget struct {
	LedgerPath                   string `json:"ledger_path,omitempty"`
	CeilingUSD                   string `json:"ceiling_usd"`
	SubscriptionMaxCallsPerStage int    `json:"subscription_max_calls_per_stage"`
}

// Freeze is the e1-freeze/1 file.
type Freeze struct {
	FinancialProtocol string        `json:"financial_protocol,omitempty"`
	Schema            string        `json:"schema"`
	Stage             string        `json:"stage"`
	PriceKey          string        `json:"price_key"` // "provider/model", key of the price table
	BackendProfileID  string        `json:"backend_profile_id"`
	RunnerSettings    FileRef       `json:"runner_settings"`
	Prompts           Prompts       `json:"prompts"`
	ResponseSchema    FileRef       `json:"response_schema"`
	InputFormat       FileRef       `json:"input_format"`
	AttemptPolicy     AttemptPolicy `json:"attempt_policy"`
	Limits            CallLimits    `json:"limits"`
	Replication       []Replication `json:"replication"`
	PriceTable        FileRef       `json:"price_table"`
	Budget            Budget        `json:"budget"`
}

// LoadedFreeze is a verified freeze with the pinned file contents loaded.
type LoadedFreeze struct {
	Freeze
	SHA256      string
	Dir         string
	Settings    []byte
	Common      []byte
	PromptA     []byte
	PromptB     []byte
	Schema      []byte
	PriceTable  *artifact.PriceTable
	PriceSHA256 string
	Ceiling     artifact.Money
}

// Provider and Model split PriceKey.
func (f Freeze) Provider() string { p, _, _ := strings.Cut(f.PriceKey, "/"); return p }

// Model is the part of PriceKey after the provider.
func (f Freeze) Model() string { _, m, _ := strings.Cut(f.PriceKey, "/"); return m }

// Prompt returns the arm's prompt bytes.
func (l *LoadedFreeze) Prompt(arm string) []byte {
	if arm == "A" {
		return l.PromptA
	}
	return l.PromptB
}

// Instructions is the system message for an arm: common + "\n\n" + arm prompt.
func (l *LoadedFreeze) Instructions(arm string) string {
	return string(l.Common) + "\n\n" + string(l.Prompt(arm))
}

// readPinned reads a pinned file. A relative path without ".." is read inside the freeze
// directory, refusing symlinks in any component; any other path may not be a symlink itself.
func (l *LoadedFreeze) readPinned(p string) ([]byte, error) {
	if !filepath.IsAbs(p) && artifact.SafeRel(p) == nil {
		return artifact.ReadInside(l.Dir, p, 64<<20)
	}
	return artifact.ReadFileLimited(l.abs(p), 64<<20)
}

func (l *LoadedFreeze) abs(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(l.Dir, filepath.FromSlash(p))
}

// LoadFreeze reads and verifies a freeze file: strict shape, every pinned file's sha256, the
// frozen prompt/schema/input-format hashes, a parseable price table that prices PriceKey.
func LoadFreeze(path string) (*LoadedFreeze, error) {
	raw, err := artifact.ReadFileLimited(path, 1<<20)
	if err != nil {
		return nil, err
	}
	l := &LoadedFreeze{SHA256: artifact.SHA256Hex(raw), Dir: filepath.Dir(path)}
	if err := artifact.DecodeStrict(raw, &l.Freeze); err != nil {
		return nil, err
	}
	f := l.Freeze
	bad := func(format string, a ...any) (*LoadedFreeze, error) {
		return nil, fmt.Errorf("%w: freeze: "+format, append([]any{artifact.ErrFormat}, a...)...)
	}
	if f.Schema != FreezeSchema || f.Stage == "" || f.BackendProfileID == "" || f.Provider() == "" || f.Model() == "" {
		return bad("bad header, stage, profile id or price_key")
	}
	if f.AttemptPolicy.MaxAttemptsPerTask < 1 || f.AttemptPolicy.MaxAttemptsPerTask > 10 || f.Limits.TimeoutMS <= 0 || f.Limits.MaxOutputTokens <= 0 || f.Budget.SubscriptionMaxCallsPerStage < 0 {
		return bad("bad attempt policy or limits")
	}
	if f.FinancialProtocol == artifact.FinancialProtocol {
		if f.Budget.LedgerPath != "" {
			return bad("retired budget.ledger_path; use a local run cap")
		}
	} else if f.FinancialProtocol != "" {
		return bad("unsupported financial_protocol")
	} else if f.Budget.LedgerPath == "" {
		return bad("budget.ledger_path is required for historical freeze")
	}

	if l.Ceiling, err = artifact.ParseMoney(f.Budget.CeilingUSD); err != nil {
		return bad("bad ceiling_usd")
	}
	seen := map[string]bool{}
	for _, r := range f.Replication {
		if r.SegmentID == "" || seen[r.SegmentID] || len(r.ReplicateIDs) == 0 {
			return bad("bad replication entry")
		}
		seen[r.SegmentID] = true
		ids := map[string]bool{}
		for _, id := range r.ReplicateIDs {
			if id == "" || ids[id] {
				return bad("bad replicate id")
			}
			ids[id] = true
		}
	}
	load := func(ref FileRef, want string) ([]byte, error) {
		if !artifact.IsSHA256(ref.SHA256) || (want != "" && ref.SHA256 != want) {
			return nil, fmt.Errorf("%w: freeze pins an unexpected hash for %s", artifact.ErrFormat, ref.Path)
		}
		b, err := l.readPinned(ref.Path)
		if err != nil {
			return nil, err
		}
		if artifact.SHA256Hex(b) != ref.SHA256 {
			return nil, fmt.Errorf("%w: pinned file %s does not match its sha256", artifact.ErrFormat, ref.Path)
		}
		return b, nil
	}
	for _, p := range []struct {
		dst  *[]byte
		ref  FileRef
		want string
	}{
		{&l.Settings, f.RunnerSettings, ""}, {&l.Common, f.Prompts.Common, FrozenCommonSHA256},
		{&l.PromptA, f.Prompts.ArmA, FrozenPromptASHA256}, {&l.PromptB, f.Prompts.ArmB, FrozenPromptBSHA256},
		{&l.Schema, f.ResponseSchema, FrozenSchemaSHA256},
	} {
		if *p.dst, err = load(p.ref, p.want); err != nil {
			return nil, err
		}
	}
	if _, err = load(f.InputFormat, FrozenInputFormatSHA256); err != nil {
		return nil, err
	}
	pt, err := load(f.PriceTable, "")
	if err != nil {
		return nil, err
	}
	if l.PriceTable, l.PriceSHA256, err = artifact.ReadPriceTable(pt); err != nil {
		return nil, err
	}
	if _, ok := l.PriceTable.Models[f.PriceKey]; !ok {
		return bad("price_key %q is not in the price table", f.PriceKey)
	}
	return l, nil
}

// replicates returns the replicate ids for a segment.
func (f Freeze) replicates(segment string) []string {
	for _, r := range f.Replication {
		if r.SegmentID == segment {
			return r.ReplicateIDs
		}
	}
	return []string{"r0"}
}
