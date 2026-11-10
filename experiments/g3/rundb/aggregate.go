package rundb

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/pricetable"
)

const maxLedgerBytes = 8 << 20

// ID is the content id of an allocation: hash(scope, stage, cap, calls cap, parent plan).
func (a Allocation) ID() string {
	h, err := ident.HashArray("g3-allocation/1", a.Scope, a.Stage, strconv.FormatInt(a.CapPico, 10), strconv.Itoa(a.CallsCap), string(a.Binding.ParentPlanID))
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
	spent         int64 // legacy stage lines and settlements: usd + unknown + open
}

func pico(m map[string]any, key string) (int64, bool) {
	v, ok := m[key]
	if !ok {
		return 0, true
	}
	s, ok := v.(string)
	if !ok {
		return 0, false
	}
	p, err := pricetable.DecimalUSDToPico(s, true)
	return p, err == nil
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

// parseLedger reads the aggregate ledger. Lines without a kind are the existing per-stage
// summary lines (usd + reserves); only allocation and settlement lines are ours; anything else
// is a foreign schema and is refused.
func parseLedger(path string) ([]ledgerLine, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil || len(b) > maxLedgerBytes {
		return nil, ident.Fail(ident.CodeUnreadable, "ledger")
	}
	var out []ledgerLine
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			return nil, ident.Fail(ident.CodeLedgerSchema, "ledger line")
		}
		l := ledgerLine{kind: str(m, "kind")}
		switch l.kind {
		case "":
			u, ok1 := pico(m, "usd")
			ur, ok2 := pico(m, "unknown_reserve_usd")
			or, ok3 := pico(m, "open_reserve_usd")
			if !ok1 || !ok2 || !ok3 {
				return nil, ident.Fail(ident.CodeLedgerSchema, "ledger line")
			}
			l.spent = u + ur + or
		case "allocation":
			c, ok := pico(m, "cap_usd")
			if !ok || str(m, "allocation_id") == "" {
				return nil, ident.Fail(ident.CodeLedgerSchema, "allocation line")
			}
			l.allocID, l.scope, l.stage, l.capPico = str(m, "allocation_id"), str(m, "budget_scope"), str(m, "stage"), c
			l.root, l.db, l.ins, l.parent = str(m, "canonical_root"), str(m, "run_db_id"), str(m, "instance_id"), str(m, "parent_plan_id")
		case "settlement":
			u, ok1 := pico(m, "usd")
			ur, ok2 := pico(m, "unknown_reserve_usd")
			or, ok3 := pico(m, "open_reserve_usd")
			if !ok1 || !ok2 || !ok3 || str(m, "allocation_id") == "" {
				return nil, ident.Fail(ident.CodeLedgerSchema, "settlement line")
			}
			l.allocID, l.spent = str(m, "allocation_id"), u+ur+or
		default:
			return nil, ident.Fail(ident.CodeLedgerSchema, "ledger kind")
		}
		out = append(out, l)
	}
	return out, sc.Err()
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
func SealAllocation(ledgerPath string, a Allocation, totalCapPico int64, now time.Time) (string, error) {
	id := a.ID()
	if id == "" || a.Scope == "" || a.Stage == "" || a.CapPico < 0 || a.CallsCap < 1 || a.Binding.CanonicalRoot == "" || a.Binding.RunDBID == "" {
		return "", ident.Fail(ident.CodeUsage, "allocation")
	}
	err := withLedgerLock(ledgerPath, func() error {
		ls, err := parseLedger(ledgerPath)
		if err != nil {
			return err
		}
		settled := map[string]int64{}
		for _, l := range ls {
			if l.kind == "settlement" {
				settled[l.allocID] = l.spent
			}
		}
		var total int64
		for _, l := range ls {
			switch l.kind {
			case "":
				total += l.spent
			case "allocation":
				if l.scope == a.Scope && l.stage == a.Stage {
					if l.allocID == id && l.root == a.Binding.CanonicalRoot && l.db == a.Binding.RunDBID && l.ins == a.Binding.InstanceID {
						return errAlreadySealed
					}
					return ident.Fail(ident.CodeIdentityDrift, "allocation "+a.Scope)
				}
				if s, ok := settled[l.allocID]; ok {
					total += s
				} else {
					total += l.capPico
				}
			}
		}
		if total+a.CapPico > totalCapPico {
			return ident.Fail(ident.CodeBudget, "total cap")
		}
		return appendLine(ledgerPath, map[string]any{"ts": now.UTC().Format(time.RFC3339), "kind": "allocation", "stage": a.Stage, "budget_scope": a.Scope,
			"allocation_id": id, "cap_usd": USD(a.CapPico), "calls_cap": a.CallsCap, "parent_plan_id": string(a.Binding.ParentPlanID),
			"canonical_root": a.Binding.CanonicalRoot, "run_db_id": a.Binding.RunDBID, "instance_id": a.Binding.InstanceID})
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
func SettleAllocation(ledgerPath string, s SettleResult, reportSHA string, now time.Time) error {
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
