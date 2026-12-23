package report

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/YegorMy/minerva/model"
)

// Report is the report_version 1 document. Every map is keyed by a reason, class or
// precision name; JSON encoding sorts the keys, so equal snapshots encode identically.
type Report struct {
	ReportVersion int          `json:"report_version"`
	Command       string       `json:"command"`
	GeneratedAt   string       `json:"generated_at"`
	Status        string       `json:"status"` // ok | holes
	Identities    Identities   `json:"identities"`
	Scope         Scope        `json:"scope"`
	Windows       []WindowRow  `json:"windows"`
	Counts        Counts       `json:"counts"`
	Ledger        LedgerReport `json:"ledger"`
	Holes         []Hole       `json:"holes"`
}

// Versions are the pinned component versions of the extraction config.
type Versions struct {
	Config           string `json:"config"`
	OutputSchema     string `json:"output_schema"`
	Segmentation     string `json:"segmentation_spec"`
	WireFormat       string `json:"wire_format"`
	VisibleParts     string `json:"visible_parts"`
	Mapping          string `json:"mapping"`
	Resolver         string `json:"resolver"`
	ApplyPolicy      string `json:"apply_policy"`
	TimePolicy       string `json:"time_policy"`
	SegmentBytes     int    `json:"segment_bytes"`
	RunnerAdapterVer string `json:"runner_adapter"`
}

// Identities are the pins of the run. Freeze is declared metadata, not a verified assertion.
type Identities struct {
	JobID             string          `json:"job_id"`
	LedgerID          string          `json:"ledger_id"`
	ConfigID          string          `json:"config_id"`
	MapperID          string          `json:"mapper_id"`
	PriceTableID      string          `json:"price_table_id"`
	RunnerProfileID   string          `json:"runner_profile_id"`
	PromptSHA256      string          `json:"prompt_sha256"`
	SchemaSHA256      string          `json:"schema_sha256"`
	Versions          Versions        `json:"versions"`
	TimeBindingSHA256 string          `json:"time_binding_sha256"`
	SourceNamespace   string          `json:"source_namespace"`
	UserVersion       int             `json:"user_version"`
	Freeze            json.RawMessage `json:"freeze,omitempty"`
}

// Scope is what the job covers.
type Scope struct {
	Space         string   `json:"space"`
	Conversations []string `json:"conversations"`
	ScopeSHA256   string   `json:"scope_sha256"`
	Windows       int      `json:"windows"`
}

// WindowRow is one window with stable references.
type WindowRow struct {
	WorkKey        string `json:"work_key"`
	ConversationID string `json:"conversation_id"`
	WindowKey      string `json:"window_key"`
	Epoch          int64  `json:"epoch"`
	Class          string `json:"class"`
	Install        string `json:"install,omitempty"`
	UnitsTotal     int    `json:"units_total"`
	UnitsCommitted int    `json:"units_committed"`
	Reason         string `json:"reason,omitempty"`
	Cause          string `json:"cause,omitempty"`
}

// ItemCounts are item-level counts over all windows whose dispositions are known.
type ItemCounts struct {
	Accepted int            `json:"accepted"`
	Rejected int            `json:"rejected"`
	ByReason map[string]int `json:"by_reason"`
	ByCause  map[string]int `json:"by_cause"`
	Notes    map[string]int `json:"notes"`
}

// EvidenceOutcomes are item-level (the resolver may stop at its first failure): accepted
// items resolved their evidence; unresolved ones are split by their original cause.
type EvidenceOutcomes struct {
	Resolved   int            `json:"resolved"`
	Unresolved int            `json:"unresolved"`
	ByCause    map[string]int `json:"by_cause"`
}

// Counts are the aggregate distributions.
type Counts struct {
	TransportRetries   int              `json:"transport_retries,omitempty"`
	ByClass            map[string]int   `json:"by_class"`
	Items              ItemCounts       `json:"items"`
	EvidenceOutcomes   EvidenceOutcomes `json:"evidence_outcomes"`
	ValidFromPrecision map[string]int   `json:"valid_from_precision"`
	OccurredPrecision  map[string]int   `json:"occurred_at_precision"`
	BodyUnavailable    int              `json:"body_unavailable"`
}

// Limits echo the pinned budget.
type Limits struct {
	Mode               string `json:"mode"`
	MaxCalls           *int64 `json:"max_calls,omitempty"`
	MaxMeteredPico     *int64 `json:"max_metered_pico,omitempty"`
	MaxUnknownAttempts *int64 `json:"max_unknown_attempts,omitempty"`
	MaxCallsPerWork    int    `json:"max_calls_per_work"`
}

// LedgerReport states what is known, what is held back and the remaining admission headroom.
// HeadroomPico (metered) is cap - known - open - unknown reserve and HeadroomCalls
// (subscription) is cap - calls, both never below zero; the other one is absent.
type LedgerReport struct {
	SubscriptionCalls int64  `json:"subscription_calls"`
	MeteredPico       int64  `json:"metered_pico"`
	UnknownAttempts   int64  `json:"unknown_attempts"`
	OpenReservePico   int64  `json:"open_reserve_pico"`
	UnknownReserve    int64  `json:"unknown_reserve_pico"`
	Limits            Limits `json:"limits"`
	HeadroomPico      *int64 `json:"headroom_pico,omitempty"`
	HeadroomCalls     *int64 `json:"headroom_calls,omitempty"`
}

// Hole is a window or conversation that is not terminal-ok. Exit code 3 iff there is one.
type Hole struct {
	ConversationID string `json:"conversation_id"`
	WorkKey        string `json:"work_key,omitempty"`
	Class          string `json:"class"`
	Reason         string `json:"reason,omitempty"`
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("report: "+format+": %w", append(a, model.ErrInvalid)...)
}

func hexSHA(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// saturating subtraction of non-negative amounts from a cap; never below zero.
func headroom(capv int64, spent ...int64) int64 {
	rem := capv
	for _, x := range spent {
		if x < 0 || x > rem {
			return 0
		}
		rem -= x
	}
	return rem
}

func classOf(c model.OutcomeClass) string {
	if c == model.OutcomeNone {
		return "not_started"
	}
	return string(c)
}

// bodyBearing classes have a recorded mapping whose body the counts need.
func bodyBearing(c model.OutcomeClass) bool {
	switch c {
	case model.OutcomeMapped, model.OutcomePartial, model.OutcomeEmpty, model.OutcomeAllRejected:
		return true
	}
	return false
}

// ReasonWindowNotStarted marks a planned window that has no work yet (report only, not a stored code).
const ReasonWindowNotStarted = "window_not_started"

// ReasonUnrecorded marks a hole whose refusal reason was never stored: unknown, not invented.
const ReasonUnrecorded = "reason_unrecorded"

// holeReason is the recorded reason of a window hole: the outcome's own reason, then the
// currency verdict of a stale window, then the reason stored with the work. An all_rejected
// window is defined by its outcome. Nothing else is guessed.
func holeReason(w WindowSnapshot) string {
	o := w.Outcome
	switch {
	case o.Reason != "":
		return string(o.Reason)
	case o.Currency != "":
		return string(o.Currency)
	case w.Work.Reason != "":
		return string(w.Work.Reason)
	case o.Class == model.OutcomeAllRejected:
		return string(model.ReasonAllItemsRejected)
	case o.Class == model.OutcomeNone:
		return ReasonWindowNotStarted
	}
	return ReasonUnrecorded
}

// needsInstall classes are applied by an installation; all_rejected has nothing to install.
func needsInstall(c model.OutcomeClass) bool {
	return c == model.OutcomeMapped || c == model.OutcomePartial || c == model.OutcomeEmpty
}

func add(m map[string]int, k string, n int) {
	if n != 0 {
		m[k] += n
	}
}

// CountDispositions folds one window's dispositions into item and evidence counts, so a
// snapshot never has to hold the dispositions themselves.
func CountDispositions(ds []model.MappingDisposition) (ItemCounts, EvidenceOutcomes) {
	items := ItemCounts{ByReason: map[string]int{}, ByCause: map[string]int{}, Notes: map[string]int{}}
	ev := EvidenceOutcomes{ByCause: map[string]int{}}
	for _, d := range ds {
		if !d.Rejected {
			items.Accepted++
			ev.Resolved++
			for _, n := range d.Notes {
				items.Notes[string(n)]++
			}
			continue
		}
		items.Rejected++
		items.ByReason[string(d.Reason)]++
		if d.Cause != "" {
			items.ByCause[string(d.Cause)]++
		}
		if d.Reason == model.ReasonEvidenceUnresolved {
			ev.Unresolved++
			if d.Cause != "" {
				ev.ByCause[string(d.Cause)]++
			}
		}
	}
	return items, ev
}

// BuildReport is a pure function of the snapshot and the meta: it reads nothing and carries no
// source, prompt, output or Statement text. A window whose body is unavailable is a hole with
// its identity and contributes no distribution; DeclaredFreeze nil leaves the freeze absent.
func BuildReport(s JobSnapshot, m ReportMeta) (Report, error) {
	if s.Job.ID == "" {
		return Report{}, invalid("snapshot has no job")
	}
	if s.SchemaVersion <= 0 {
		return Report{}, invalid("snapshot has no schema version")
	}
	if m.Command == "" || m.GeneratedAt.IsZero() {
		return Report{}, invalid("command and generated_at are required")
	}
	var freeze json.RawMessage
	if m.DeclaredFreeze != nil {
		raw := bytes.TrimSpace([]byte(*m.DeclaredFreeze))
		var c bytes.Buffer
		if len(raw) == 0 || raw[0] != '{' || json.Compact(&c, raw) != nil {
			return Report{}, invalid("declared freeze must be a JSON object")
		}
		freeze = c.Bytes()
	}

	wins := append([]WindowSnapshot(nil), s.Windows...)
	sort.SliceStable(wins, func(i, j int) bool {
		a, b := wins[i].Work, wins[j].Work
		if a.ConversationID != b.ConversationID {
			return a.ConversationID < b.ConversationID
		}
		if a.Ordinal != b.Ordinal {
			return a.Ordinal < b.Ordinal
		}
		return a.WorkKey < b.WorkKey
	})
	seen := map[string]bool{}
	mappers := map[string]bool{}
	r := Report{ReportVersion: Version, Command: m.Command, GeneratedAt: m.GeneratedAt.UTC().Format(time.RFC3339), Windows: []WindowRow{}, Holes: []Hole{}}
	c := &r.Counts
	c.ByClass = map[string]int{}
	c.Items = ItemCounts{ByReason: map[string]int{}, ByCause: map[string]int{}, Notes: map[string]int{}}
	c.EvidenceOutcomes = EvidenceOutcomes{ByCause: map[string]int{}}
	c.ValidFromPrecision, c.OccurredPrecision = map[string]int{}, map[string]int{}

	for _, w := range wins {
		if w.Work.WorkKey == "" || seen[w.Work.WorkKey] {
			return Report{}, invalid("window work keys must be present and unique")
		}
		seen[w.Work.WorkKey] = true
		o := w.Outcome
		row := WindowRow{WorkKey: w.Work.WorkKey, ConversationID: w.Work.ConversationID, WindowKey: string(w.Work.WindowKey), Epoch: o.Epoch,
			Class: classOf(o.Class), Reason: string(o.Reason), Cause: string(o.Cause)}
		if row.Epoch == 0 {
			row.Epoch = w.Work.CurrentEpoch
		}
		if w.Install != nil {
			row.Install, row.UnitsTotal, row.UnitsCommitted = w.Install.Install, w.Install.UnitsTotal, w.Install.UnitsCommitted
		}
		r.Windows = append(r.Windows, row)
		c.ByClass[row.Class]++
		c.TransportRetries += w.TransportRetries
		if o.MapperID != "" {
			mappers[o.MapperID] = true
		}
		c.Items.Accepted += w.Items.Accepted
		c.Items.Rejected += w.Items.Rejected
		c.EvidenceOutcomes.Resolved += w.Evidence.Resolved
		c.EvidenceOutcomes.Unresolved += w.Evidence.Unresolved
		for k, n := range w.Items.ByReason {
			add(c.Items.ByReason, k, n)
		}
		for k, n := range w.Items.ByCause {
			add(c.Items.ByCause, k, n)
		}
		for k, n := range w.Items.Notes {
			add(c.Items.Notes, k, n)
		}
		for k, n := range w.Evidence.ByCause {
			add(c.EvidenceOutcomes.ByCause, k, n)
		}
		if w.Precision != nil {
			for k, n := range w.Precision.ValidFrom {
				add(c.ValidFromPrecision, k, n)
			}
			for k, n := range w.Precision.OccurredAt {
				add(c.OccurredPrecision, k, n)
			}
		}
		hole := func(class string) {
			r.Holes = append(r.Holes, Hole{ConversationID: w.Work.ConversationID, WorkKey: w.Work.WorkKey, Class: class, Reason: holeReason(w)})
		}
		switch {
		case bodyBearing(o.Class) && w.Precision == nil:
			c.BodyUnavailable++
			hole("body_unavailable")
		case needsInstall(o.Class):
			if w.Install == nil || !w.Install.Complete {
				hole("not_applied") // mapped is not applied
			}
		default:
			hole(row.Class)
		}
	}
	for _, u := range s.Unstarted {
		if u.WorkKey == "" || seen[u.WorkKey] {
			return Report{}, invalid("unstarted window work keys must be present and unique")
		}
		seen[u.WorkKey] = true
		c.ByClass["not_started"]++
		r.Holes = append(r.Holes, Hole{ConversationID: u.ConversationID, WorkKey: u.WorkKey, Class: "not_started", Reason: ReasonWindowNotStarted})
	}
	for _, h := range s.Sources {
		r.Holes = append(r.Holes, Hole{ConversationID: h.ConversationID, WorkKey: h.WorkKey, Class: "source_" + string(h.Status), Reason: string(h.Reason)})
	}
	sort.SliceStable(r.Holes, func(i, j int) bool {
		a, b := r.Holes[i], r.Holes[j]
		if a.ConversationID != b.ConversationID {
			return a.ConversationID < b.ConversationID
		}
		if a.WorkKey != b.WorkKey {
			return a.WorkKey < b.WorkKey
		}
		return a.Class < b.Class
	})
	r.Status = "ok"
	if len(r.Holes) > 0 {
		r.Status = "holes"
	}

	cfg := s.Job.Config
	ms := make([]string, 0, len(mappers))
	for id := range mappers {
		ms = append(ms, id)
	}
	sort.Strings(ms)
	r.Identities = Identities{JobID: s.Job.ID, LedgerID: s.Job.LedgerID, ConfigID: cfg.ID(), MapperID: strings.Join(ms, ","), PriceTableID: s.Job.PriceTableID,
		RunnerProfileID: cfg.RunnerProfileID, PromptSHA256: cfg.PromptSHA256, SchemaSHA256: cfg.SchemaSHA256,
		Versions: Versions{Config: cfg.Version, OutputSchema: cfg.OutputSchemaVer, Segmentation: cfg.SegmentationSpec, WireFormat: cfg.WireFormat, VisibleParts: cfg.VisibleParts,
			Mapping: cfg.MappingVersion, Resolver: cfg.ResolverVersion, ApplyPolicy: cfg.ApplyPolicy, TimePolicy: cfg.TimePolicy, SegmentBytes: cfg.SegmentBytes,
			RunnerAdapterVer: cfg.RunnerProfile.AdapterVersion},
		TimeBindingSHA256: cfg.TimeBindingSHA256, SourceNamespace: cfg.SourceNamespace, UserVersion: s.SchemaVersion, Freeze: freeze}

	scope := append([]string(nil), s.Job.Scope...)
	sort.Strings(scope)
	sb, _ := json.Marshal(scope)
	r.Scope = Scope{Space: s.Job.SpaceID, Conversations: scope, ScopeSHA256: hexSHA(sb), Windows: len(r.Windows) + len(s.Unstarted)}

	t, b := s.Ledger, s.Job.Budget
	r.Ledger = LedgerReport{SubscriptionCalls: t.SubscriptionCalls, MeteredPico: t.MeteredPicoUSD, UnknownAttempts: t.UnknownAttempts, OpenReservePico: t.OpenReservedPico,
		UnknownReserve: t.UnknownReservedPico, Limits: Limits{Mode: b.Mode, MaxCalls: b.MaxCalls, MaxMeteredPico: b.MaxMeteredPico, MaxUnknownAttempts: b.MaxUnknownAttempts, MaxCallsPerWork: b.MaxCallsPerWork}}
	if b.Mode == model.BudgetMetered && b.MaxMeteredPico != nil {
		h := headroom(*b.MaxMeteredPico, t.MeteredPicoUSD, t.OpenReservedPico, t.UnknownReservedPico)
		r.Ledger.HeadroomPico = &h
	}
	if b.Mode == model.BudgetSubscription && b.MaxCalls != nil {
		h := headroom(*b.MaxCalls, t.SubscriptionCalls)
		r.Ledger.HeadroomCalls = &h
	}
	return r, nil
}
