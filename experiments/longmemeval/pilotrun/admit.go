package pilotrun

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/e1/extract"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/runner"
	runnerconfig "aluna/minerva/runner/config"
)

// canonPath is the canonical identity of a file path: absolute, with every symlink of the
// existing part resolved. A path that does not exist yet is canonical through its directory.
func canonPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r, nil
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, filepath.Base(abs)), nil
}

func sameLedger(a, b string) (bool, error) {
	ca, err := canonPath(a)
	if err != nil {
		return false, err
	}
	cb, err := canonPath(b)
	if err != nil {
		return false, err
	}
	if ca == cb {
		return true, nil
	}
	ia, ea := os.Stat(ca)
	ib, eb := os.Stat(cb)
	return ea == nil && eb == nil && os.SameFile(ia, ib), nil
}

// checkLedgerPin binds the actual ledger to the manifest's budget: it is the pinned LME ledger
// (by its repository-relative path), its bytes still begin with the exact historical prefix whose
// sha256 the manifest recorded, and that prefix carries exactly the recorded prior spend.
// Appends after the freeze (the framed dev check, a resumed run) are legitimate.
func (e *Env) checkLedgerPin() error {
	b := e.M.Budget
	canon, err := canonPath(e.Ledger.Path)
	if err != nil {
		return err
	}
	want := "/" + strings.TrimPrefix(filepath.ToSlash(b.LedgerPath), "/")
	if !strings.HasSuffix(filepath.ToSlash(canon), want) {
		return fmt.Errorf("ledger %s is not the pinned ledger %s", canon, b.LedgerPath)
	}
	raw, err := os.ReadFile(canon)
	if err != nil {
		return fmt.Errorf("pinned ledger is unreadable: %w", err)
	}
	h := sha256.New()
	matched := -1
	if hex.EncodeToString(h.Sum(nil)) == b.LedgerSHA256 {
		matched = 0
	}
	for pos := 0; matched < 0 && pos < len(raw); {
		i := bytes.IndexByte(raw[pos:], '\n')
		if i < 0 {
			break
		}
		h.Write(raw[pos : pos+i+1])
		pos += i + 1
		if hex.EncodeToString(h.Sum(nil)) == b.LedgerSHA256 {
			matched = pos
		}
	}
	if matched < 0 {
		return errors.New("the ledger does not extend the pinned historical ledger (replaced, truncated or edited)")
	}
	tot, err := artifact.ReplayLedgerBytes(raw[:matched])
	if err != nil {
		return fmt.Errorf("pinned ledger prefix does not replay: %w", err)
	}
	committed, err := tot.Committed()
	if err != nil {
		return err
	}
	if got := pilot.NanoUSD(int64(committed) / nanoToPico); got != b.SpentBefore {
		return fmt.Errorf("pinned ledger prefix carries %d nano-USD, the manifest records %d", got, b.SpentBefore)
	}
	return nil
}

func freezeLedgerPath(lf *extract.LoadedFreeze) string {
	p := lf.Budget.LedgerPath
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(lf.Dir, filepath.FromSlash(p))
}

// checkFreeze verifies the cell's freeze belongs to the stage, the exact ledger file and the
// ceiling of this run, and that it agrees with the outer manifest (model profile, settings, price
// table, tariff key, attempt policy, limits, r0-only replication).
func (e *Env) checkFreeze(c pilot.Cell, stage string) error {
	lf, err := extract.LoadFreeze(e.FreezePath[c])
	if err != nil {
		return err
	}
	name := e.FreezePath[c]
	if lf.Stage != stage {
		return fmt.Errorf("freeze %s has stage %q, this run uses %q", name, lf.Stage, stage)
	}
	if lf.Ceiling != e.ceiling() {
		return fmt.Errorf("freeze %s ceiling %s differs from the ledger ceiling %s", name, lf.Ceiling, e.ceiling())
	}
	same, err := sameLedger(freezeLedgerPath(lf), e.Ledger.Path)
	if err != nil {
		return err
	}
	if !same {
		return fmt.Errorf("freeze %s accounts against another ledger file than this run", name)
	}
	return e.crossCheckFreeze(c, lf)
}

// crossCheckFreeze compares one extraction freeze with the manifest's declaration of its lane.
func (e *Env) crossCheckFreeze(c pilot.Cell, lf *extract.LoadedFreeze) error {
	p, err := e.profile(c.ExtractorProfile)
	if err != nil {
		return err
	}
	name := e.FreezePath[c]
	switch {
	case p.Role != pilot.RoleExtractor:
		return fmt.Errorf("freeze %s: profile %s is not an extractor", name, p.ID)
	case lf.BackendProfileID != p.ID:
		return fmt.Errorf("freeze %s declares backend profile %q, the manifest lane uses %q", name, lf.BackendProfileID, p.ID)
	case lf.PriceKey != p.PriceKey:
		return fmt.Errorf("freeze %s price key %q differs from the manifest %q", name, lf.PriceKey, p.PriceKey)
	case sha(lf.Settings) != p.ProfileSHA256:
		return fmt.Errorf("freeze %s runner settings differ from the manifest profile %s", name, p.ID)
	case lf.PriceSHA256 != e.M.Budget.PriceTable.SHA256:
		return fmt.Errorf("freeze %s price table differs from the manifest price table", name)
	case lf.AttemptPolicy.MaxAttemptsPerTask != e.M.Retry.MaxAttempts:
		return fmt.Errorf("freeze %s allows %d attempts per task, the manifest %d", name, lf.AttemptPolicy.MaxAttemptsPerTask, e.M.Retry.MaxAttempts)
	case lf.Limits.TimeoutMS != e.M.Retry.TimeoutSeconds*1000:
		return fmt.Errorf("freeze %s call timeout %d ms differs from the manifest %d s", name, lf.Limits.TimeoutMS, e.M.Retry.TimeoutSeconds)
	}
	for _, r := range lf.Replication {
		if len(r.ReplicateIDs) != 1 || r.ReplicateIDs[0] != "r0" {
			return fmt.Errorf("freeze %s replicates segment %s beyond r0; the main run is r0 only", name, r.SegmentID)
		}
	}
	return nil
}

// checkProfiles compares what the manifest DECLARES for each model profile (backend, model,
// effort, tariff key) with what the settings bytes parse to and with the actual backend that
// will make the calls. A hashed-but-different settings file cannot pass as the declared model.
func (e *Env) checkProfiles() error {
	for _, p := range e.M.Profiles {
		if err := e.checkProfile(p, e.Backends[p.ID], e.Settings[p.ID]); err != nil {
			return err
		}
	}
	return nil
}

// checkProfile checks one declared profile against its settings bytes and the actual backend.
func (e *Env) checkProfile(p pilot.ModelProfile, be runner.Backend, sb []byte) error {
	if be == nil {
		return fmt.Errorf("profile %s has no backend", p.ID)
	}
	if err := checkProfileSettings(p, sb); err != nil {
		return err
	}
	bp := be.Profile()
	wantKind := map[string]string{pilot.BackendAPI: "openai-compatible", pilot.BackendCLI: "claude-cli"}[p.Backend]
	if wantKind == "" || bp.Kind != wantKind {
		return fmt.Errorf("profile %s declares backend %q but the actual backend is %q", p.ID, p.Backend, bp.Kind)
	}
	if bp.Model != p.Model {
		return fmt.Errorf("profile %s declares model %q but the actual backend uses %q", p.ID, p.Model, bp.Model)
	}
	if bp.ReasoningEffort != p.Effort {
		return fmt.Errorf("profile %s declares effort %q but the actual backend uses %q", p.ID, p.Effort, bp.ReasoningEffort)
	}
	if p.Role == pilot.RoleJudge {
		return nil
	}
	if e.Price == nil {
		return errors.New("environment has no price table")
	}
	if _, ok := e.Price.Models[p.PriceKey]; !ok {
		return fmt.Errorf("profile %s price key %q is not in the price table", p.ID, p.PriceKey)
	}
	return nil
}

// checkProfileSettings checks the exact settings bytes of a profile against its pin and its
// declaration, without any backend.
func checkProfileSettings(p pilot.ModelProfile, sb []byte) error {
	if sha(sb) != p.ProfileSHA256 {
		return fmt.Errorf("profile %s settings differ from the manifest pin", p.ID)
	}
	st, err := runnerconfig.Parse(sb)
	if err != nil {
		return fmt.Errorf("profile %s settings: %w", p.ID, err)
	}
	return declaredMatchesSettings(p, st)
}

// declaredMatchesSettings checks a manifest profile declaration against parsed runner settings.
func declaredMatchesSettings(p pilot.ModelProfile, st runnerconfig.Settings) error {
	switch p.Backend {
	case pilot.BackendAPI:
		u, err := url.Parse(st.BaseURL)
		if st.Provider != runnerconfig.ProviderOpenAICompatible || err != nil || u.Hostname() != "api.openai.com" {
			return fmt.Errorf("profile %s declares the OpenAI API but its settings target %q (%s)", p.ID, st.BaseURL, st.Provider)
		}
		if p.PriceKey != "openai/"+st.Model {
			return fmt.Errorf("profile %s price key %q does not match the settings route openai/%s", p.ID, p.PriceKey, st.Model)
		}
	case pilot.BackendCLI:
		if st.Provider != runnerconfig.ProviderClaudeCLI || p.PriceKey != "" {
			return fmt.Errorf("profile %s declares claude-cli but its settings use %q", p.ID, st.Provider)
		}
	default:
		return fmt.Errorf("profile %s: unknown backend %q", p.ID, p.Backend)
	}
	if st.Model != p.Model {
		return fmt.Errorf("profile %s declares model %q but its settings use %q", p.ID, p.Model, st.Model)
	}
	if st.ReasoningEffort != p.Effort {
		return fmt.Errorf("profile %s declares effort %q but its settings use %q", p.ID, p.Effort, st.ReasoningEffort)
	}
	return nil
}

// admit completes every freeze, ledger and settings check for ALL cells before any model call.
func (e *Env) admit() error {
	if err := e.checkProfiles(); err != nil {
		return err
	}
	if err := e.checkLedgerPin(); err != nil {
		return err
	}
	for _, c := range e.cells() {
		if c.Representation == pilot.Raw {
			continue
		}
		if e.FreezePath[c] == "" {
			return fmt.Errorf("cell %s has no freeze", cellName(c))
		}
		if err := e.checkFreeze(c, e.stageExtract(c.ExtractorProfile)); err != nil {
			return err
		}
	}
	return nil
}
