package rundb

import (
	"bufio"
	"bytes"
	"encoding/json"
	"math"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/pricetable"
	"aluna/minerva/runner"
)

const maxLedgerBytes = 8 << 20

// ID is the content id of an allocation. Legacy G3 funding: hash(scope, stage, cap, calls cap,
// parent plan), byte for byte what it always was (the G3 ledger path is not part of it).
// Anthropic funding: "g3-allocation/2" with the resolved funding in the hash, so the same stage
// funded from another ledger is another allocation. An unresolvable funding has no id.
func (a Allocation) ID() string {
	rf, err := a.Funding.Resolve()
	if err != nil {
		return ""
	}
	var h ident.SHA256
	if rf.IsLedgerBound() {
		h, err = ident.HashArray("g3-allocation/2", a.Scope, a.Stage, strconv.FormatInt(a.CapPico, 10), strconv.Itoa(a.CallsCap), string(a.Binding.ParentPlanID),
			rf.Source, rf.LedgerPath, strconv.FormatInt(rf.TotalCapPico, 10))
	} else {
		h, err = ident.HashArray("g3-allocation/1", a.Scope, a.Stage, strconv.FormatInt(a.CapPico, 10), strconv.Itoa(a.CallsCap), string(a.Binding.ParentPlanID))
	}
	if err != nil {
		return ""
	}
	return string(h)
}

const picoPerUSD = 1_000_000_000_000

// USD renders pico dollars as a plain decimal string.
func USD(p int64) string {
	whole, frac := p/picoPerUSD, p%picoPerUSD
	s := strconv.FormatInt(whole, 10)
	if frac == 0 {
		return s
	}
	f := strconv.FormatInt(frac+picoPerUSD, 10)[1:]
	return s + "." + strings.TrimRight(f, "0")
}

type ledgerLine struct {
	kind          string
	allocID       string
	scope, stage  string
	capPico       int64
	root, db, ins string
	parent        string
	calls         int
	funding       string // optional funding_source of an allocation line ("" = legacy G3)
	spent         int64  // legacy stage lines and settlements: usd + unknown + open
}

func addPico(a, b int64) (int64, bool) {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return 0, false
	}
	return a + b, true
}

func bad(where string) error { return ident.Fail(ident.CodeLedgerSchema, where) }

// field returns a required non-empty string field.
func field(m map[string]any, k string) (string, bool) {
	s, ok := m[k].(string)
	return s, ok && s != ""
}

// usdField returns a required plain-decimal amount in pico dollars.
func usdField(m map[string]any, k string) (int64, bool) {
	s, ok := m[k].(string)
	if !ok {
		return 0, false
	}
	p, err := pricetable.DecimalUSDToPico(s, true)
	return p, err == nil
}

func sum3(m map[string]any) (int64, bool) {
	u, ok1 := usdField(m, "usd")
	ur, ok2 := usdField(m, "unknown_reserve_usd")
	or, ok3 := usdField(m, "open_reserve_usd")
	if !ok1 || !ok2 || !ok3 {
		return 0, false
	}
	t, ok := addPico(u, ur)
	if !ok {
		return 0, false
	}
	return addPico(t, or)
}

// parseLedger is the fail-closed adapter of the aggregate ledger. Every line is strict JSON
// (no duplicate keys) with an exact shape. A line without a "kind" key is a legacy per-stage
// summary and needs stage, usd, unknown_reserve_usd and open_reserve_usd; a present kind must
// be the string allocation or settlement with its required fields; anything else, a settlement
// without its allocation, or a repeated allocation or settlement id is refused.
func parseLedger(path string) ([]ledgerLine, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil || len(b) > maxLedgerBytes {
		return nil, ident.Fail(ident.CodeUnreadable, "ledger")
	}
	var out []ledgerLine
	allocs, settles := map[string]bool{}, map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var m map[string]any
		if runner.ValidateStrictJSON(raw, 8) != nil || json.Unmarshal(raw, &m) != nil || m == nil {
			return nil, bad("ledger line")
		}
		var l ledgerLine
		kindRaw, hasKind := m["kind"]
		if hasKind {
			k, ok := kindRaw.(string)
			if !ok {
				return nil, bad("ledger kind")
			}
			l.kind = k
		}
		switch {
		case !hasKind:
			if _, ok := field(m, "stage"); !ok {
				return nil, bad("stage line")
			}
			t, ok := sum3(m)
			if !ok {
				return nil, bad("stage line amounts")
			}
			l.spent = t
		case l.kind == "allocation":
			c, ok := usdField(m, "cap_usd")
			calls, okc := m["calls_cap"].(float64)
			var ok2 [7]bool
			l.allocID, ok2[0] = field(m, "allocation_id")
			l.scope, ok2[1] = field(m, "budget_scope")
			l.stage, ok2[2] = field(m, "stage")
			l.root, ok2[3] = field(m, "canonical_root")
			l.db, ok2[4] = field(m, "run_db_id")
			l.ins, ok2[5] = field(m, "instance_id")
			l.parent, ok2[6] = field(m, "parent_plan_id")
			for _, o := range ok2 {
				ok = ok && o
			}
			if fs, has := m["funding_source"]; has {
				var isStr bool
				if l.funding, isStr = fs.(string); !isStr || l.funding != FundingAnthropic && l.funding != FundingLMEOpenAI && l.funding != FundingBigMemory {
					return nil, bad("allocation funding")
				}
			}
			if !ok || !okc || calls < 1 || allocs[l.allocID] {
				return nil, bad("allocation line")
			}
			l.capPico, l.calls = c, int(calls)
			allocs[l.allocID] = true
		case l.kind == "settlement":
			var ok bool
			l.allocID, ok = field(m, "allocation_id")
			t, ok2 := sum3(m)
			if !ok || !ok2 || settles[l.allocID] || !allocs[l.allocID] {
				return nil, bad("settlement line")
			}
			l.spent = t
			settles[l.allocID] = true
		default:
			return nil, bad("ledger kind")
		}
		out = append(out, l)
	}
	if sc.Err() != nil {
		return nil, bad("ledger line")
	}
	return out, nil
}

// ledgerSpent is what the ledger has committed: every legacy stage line, every settlement and
// the cap of every allocation that is not settled yet (whoever the consumer is).
func ledgerSpent(ls []ledgerLine, skipAlloc string) (int64, error) {
	settled := map[string]int64{}
	for _, l := range ls {
		if l.kind == "settlement" {
			settled[l.allocID] = l.spent
		}
	}
	var total int64
	for _, l := range ls {
		add := int64(0)
		switch l.kind {
		case "":
			add = l.spent
		case "allocation":
			if l.allocID == skipAlloc {
				continue
			}
			add = l.capPico
			if s, ok := settled[l.allocID]; ok {
				add = s
			}
		}
		var ok bool
		if total, ok = addPico(total, add); !ok {
			return 0, bad("ledger total")
		}
	}
	return total, nil
}

// CommittedPico reads settled spend plus still-open allocations without creating files.
func CommittedPico(path string) (int64, error) {
	ls, err := parseLedger(path)
	if err != nil {
		return 0, err
	}
	return ledgerSpent(ls, "")
}

// ledgerGuard is the per-admission check of an Anthropic-funded stage, run under the ledger
// lock: the global ceiling, and that this stage's own allocation line is still in the ledger,
// open, and equal in every term (scope, stage, cap, calls cap, parent, run db, instance, root,
// funding) to the binding this stage recorded when it was sealed. A lost, truncated, replaced,
// altered or closed ledger refuses (budget_blocked) instead of counting as zero spend or as a
// larger allowance.
func ledgerGuard(f ResolvedFunding, b *allocBinding, root string) error {
	if b == nil {
		return ident.Fail(ident.CodeBudget, "allocation binding not recorded")
	}
	ls, err := parseLedger(f.LedgerPath)
	if err != nil {
		return err
	}
	total, err := ledgerSpent(ls, "")
	if err != nil {
		return err
	}
	if total > f.TotalCapPico {
		return ident.Fail(ident.CodeBudget, "ledger ceiling")
	}
	found := false
	for _, l := range ls {
		if l.kind == "settlement" && l.allocID == b.id {
			return ident.Fail(ident.CodeBudget, "allocation settled")
		}
		if l.kind == "allocation" && l.allocID == b.id {
			if l.scope != b.scope || l.stage != b.stage || l.capPico != b.capPico || l.calls != b.callsCap || l.parent != b.parent || l.db != b.dbID ||
				l.ins != b.instance || l.root != b.root || b.root != root || l.funding != f.Source {
				return ident.Fail(ident.CodeBudget, "allocation changed")
			}
			found = true
		}
	}
	if !found {
		return ident.Fail(ident.CodeBudget, "allocation missing from the ledger")
	}
	return nil
}

// VerifyAllocation checks that the aggregate ledger holds exactly this allocation, bound to
// the same root, run.db id and instance, and not settled. Execution needs it before admission.
// An Anthropic-funded allocation must be verified in its own ledger, never in another one.
func VerifyAllocation(ledgerPath string, a Allocation) error {
	if ledgerPath == "" {
		return ident.Fail(ident.CodeBudget, "no aggregate ledger")
	}
	if rf, err := a.Funding.Resolve(); err != nil {
		return ident.Fail(ident.CodeUsage, "allocation funding")
	} else if rf.IsLedgerBound() && rf.LedgerPath != ledgerPath {
		return ErrFundingMismatch
	}
	return withLedgerLock(ledgerPath, func() error {
		ls, err := parseLedger(ledgerPath)
		if err != nil {
			return err
		}
		found := false
		for _, l := range ls {
			if l.kind == "settlement" && l.allocID == a.ID() {
				return ident.Fail(ident.CodeBudget, "allocation closed")
			}
			if l.kind == "allocation" && l.scope == a.Scope && l.stage == a.Stage {
				if l.allocID != a.ID() || l.root != a.Binding.CanonicalRoot || l.db != a.Binding.RunDBID || l.ins != a.Binding.InstanceID || l.parent != string(a.Binding.ParentPlanID) {
					return ident.Fail(ident.CodeIdentityDrift, "allocation binding")
				}
				found = true
			}
		}
		if !found {
			return ident.Fail(ident.CodeBudget, "no allocation for this run")
		}
		return nil
	})
}

// withLedgerLock runs fn holding an exclusive flock beside the ledger file.
func withLedgerLock(path string, fn func() error) error {
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return ident.Fail(ident.CodeUnreadable, "ledger lock")
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return ident.Fail(ident.CodeUnreadable, "ledger lock")
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

func appendLine(path string, m map[string]any) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return ident.Fail(ident.CodeUnreadable, "ledger")
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		return ident.Fail(ident.CodeUnreadable, "ledger")
	}
	if err := f.Sync(); err != nil {
		return ident.Fail(ident.CodeUnreadable, "ledger")
	}
	return nil
}

// SealAllocation appends the allocation line under the ledger's file lock. It is idempotent
// for the same binding; any other binding, parent plan or cap for the same scope and stage is
// identity_drift, and the sum of allocations may not exceed totalCapPico.
func SealAllocation(a Allocation, now time.Time) (string, error) {
	rf, err := a.Funding.Resolve()
	if err != nil || rf.LedgerPath == "" {
		return "", ident.Fail(ident.CodeUsage, "allocation funding")
	}
	ledgerPath, totalCapPico := rf.LedgerPath, rf.TotalCapPico
	id := a.ID()
	if id == "" || a.Scope == "" || a.Stage == "" || a.CapPico < 0 || a.CallsCap < 1 || a.Binding.CanonicalRoot == "" || a.Binding.RunDBID == "" {
		return "", ident.Fail(ident.CodeUsage, "allocation")
	}
	err = withLedgerLock(ledgerPath, func() error {
		ls, err := parseLedger(ledgerPath)
		if err != nil {
			return err
		}
		for _, l := range ls {
			if l.kind == "allocation" && l.scope == a.Scope && l.stage == a.Stage {
				if l.allocID == id && l.root == a.Binding.CanonicalRoot && l.db == a.Binding.RunDBID && l.ins == a.Binding.InstanceID {
					return errAlreadySealed
				}
				return ident.Fail(ident.CodeIdentityDrift, "allocation "+a.Scope)
			}
		}
		total, err := ledgerSpent(ls, "")
		if err != nil {
			return err
		}
		if t, ok := addPico(total, a.CapPico); !ok || t > totalCapPico {
			return ident.Fail(ident.CodeBudget, "total cap")
		}
		line := map[string]any{"ts": now.UTC().Format(time.RFC3339), "kind": "allocation", "stage": a.Stage, "budget_scope": a.Scope,
			"allocation_id": id, "cap_usd": USD(a.CapPico), "calls_cap": a.CallsCap, "parent_plan_id": string(a.Binding.ParentPlanID),
			"canonical_root": a.Binding.CanonicalRoot, "run_db_id": a.Binding.RunDBID, "instance_id": a.Binding.InstanceID}
		if rf.IsLedgerBound() {
			line["funding_source"] = rf.Source
		}
		return appendLine(ledgerPath, line)
	})
	if err == errAlreadySealed {
		return id, nil
	}
	if err != nil {
		return "", err
	}
	return id, nil
}

var errAlreadySealed = ident.Fail(ident.CodeExists, "allocation")

// SettleAllocation appends the settlement line once.
//
// The ledger and total come only from f. When either side is the Anthropic funding, f must equal
// the funding recorded in the scope (SettleResult.Funding) exactly, or nothing is written
// (ErrFundingMismatch): one allocation lives in exactly one ledger.
func SettleAllocation(s SettleResult, f ResolvedFunding, reportSHA string, now time.Time) error {
	if (s.Funding.IsLedgerBound() || f.IsLedgerBound()) && s.Funding != f {
		return ErrFundingMismatch
	}
	ledgerPath := f.LedgerPath
	if ledgerPath == "" {
		return ident.Fail(ident.CodeBudget, "no aggregate ledger")
	}
	return withLedgerLock(ledgerPath, func() error {
		ls, err := parseLedger(ledgerPath)
		if err != nil {
			return err
		}
		found := false
		for _, l := range ls {
			if l.allocID != s.AllocationID {
				continue
			}
			if l.kind == "settlement" {
				return nil
			}
			found = found || l.kind == "allocation"
		}
		if !found {
			return ident.Fail(ident.CodeUsage, "settlement of an unknown allocation")
		}
		return appendLine(ledgerPath, map[string]any{"ts": now.UTC().Format(time.RFC3339), "kind": "settlement", "allocation_id": s.AllocationID,
			"usd": USD(s.SettledPico), "unknown_reserve_usd": USD(s.UnknownReservePico), "open_reserve_usd": USD(s.OpenReservePico),
			"released_usd": USD(s.ReleasedPico), "report_sha256": reportSHA})
	})
}
