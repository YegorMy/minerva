package model

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/runner"
)

func xh(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func testProfile() runner.Profile {
	return runner.Profile{Kind: "fake", Model: "m", ModelRevision: "r1", MaxOutputTokens: 4096, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "a1"}
}

func testBinding() TimeBinding {
	return TimeBinding{Version: TimeBindingVersion, Provider: "chatgpt", Origin: "export", ScopeKind: "corpus", ScopeID: "g3", Zone: "Europe/Moscow"}
}

func testConfig() ExtractionConfig {
	p := testProfile()
	return ExtractionConfig{
		Version: ConfigVersion, PromptSHA256: xh("prompt"), SchemaSHA256: xh("schema"), OutputSchemaVer: "extraction-output/1",
		RunnerProfile: p, RunnerProfileID: RunnerProfileDigest(p), SegmentationSpec: xh("spec"), SegmentBytes: 16384,
		WireFormat: WireFormatVersion, VisibleParts: VisiblePartsVersion, MappingVersion: MappingVersion, ResolverVersion: ResolverVersion,
		ApplyPolicy: ApplyPolicyVersion, TimePolicy: TimePolicyVersion, TimeBindingSHA256: testBinding().SHA256(), SourceNamespace: "g3-dev",
	}
}

// Golden vectors: a change here means a change of identity of stored work.
func TestGoldenIdentityVectors(t *testing.T) {
	cfg := testConfig()
	// Stored v1 work keeps its identity after the current visibility version changes.
	cfg.VisibleParts = "visible-parts/1"
	cfg.TimePolicy = "time-policy/1"         // stored work keeps its identity after the time policy bump
	cfg.ResolverVersion = "quote-resolver/1" // stored work keeps its identity after the resolver bump
	wk := ComputeWindowKey(WindowKeyInput{SegmentationSpec: xh("spec"), SegmentBytes: 16384, WireFormat: WireFormatVersion, ConversationID: "c1", ContextID: "ctx1",
		WireSHA256: xh("wire"), Slices: []WindowKeySlice{{"e1", 1, 0, 0, 10, xh("p")}}})
	work := WorkKey("sp", "alice", "c1", wk, cfg.ID())
	plan := goldenPlan()
	id := ApplyID(plan)
	k := plan.Members[0].Key
	fences := []WorkFence{{WorkKey: work, Epoch: 1, ClaimSeq: 3}}
	got := map[string]string{
		"TimeBinding":    testBinding().SHA256(),
		"ConfigID":       cfg.ID(),
		"WindowKey":      string(wk),
		"WorkKey":        work,
		"PlanSHA256":     plan.SHA256(),
		"ApplyID":        id,
		"RequestID":      RequestID(id, k),
		"WorkFences":     WorkFencesSHA256(fences),
		"WorkFencesNone": WorkFencesSHA256(nil),
	}
	want := map[string]string{
		"TimeBinding":    "bda63dd74a41a744624399247e55cebb34e2ce5de86b85396942d5386b1e42c0",
		"ConfigID":       "691efa2fad0644cf552f5800492c5e3ec9281412198d81f30b3294f85a1f1bfc",
		"WindowKey":      "01ceae950ad54d45c5ae69099e2c8ccd2d9c461670198304e088d39687531e8b",
		"WorkKey":        "ee114fb10158647ead79a9590f2725b52236ced2112db34368e0dec42013e116",
		"PlanSHA256":     "37b434bac2a7d84cdad5fd017836e2527c04522d39d85b21e4ccfaf741028d43",
		"ApplyID":        "cb9eafb7962366d760c8244d2333d998dad245a3c44664851441c679658edb4c",
		"RequestID":      "xa2:f5775e4a1bf484db2e3a830635e6b1ff30707befaee63566b9eea05cca4ec0d0",
		"WorkFences":     "30eb279e2777356850991e8911d602624cf18ea78416900f793328390c7edb5f",
		"WorkFencesNone": "2fc4c8ee655d21dee06c1f471f05ffe5db4f72294d81854e35fe0bbc075627c7",
	}
	for name, g := range got {
		if g != want[name] {
			t.Errorf("%s = %q, want %q", name, g, want[name])
		}
	}
	if len(RequestID(id, k)) != 68 || !strings.HasPrefix(RequestID(id, k), "xa2:") {
		t.Fatalf("request id shape %q", RequestID(id, k))
	}
}

func goldenPlan() ApplyPlan {
	wk := xh("work")
	return ApplyPlan{
		Version: ApplyPlanVersion, Kind: PlanItem, SpaceID: "sp", Principal: "alice", ConfigID: xh("cfg"),
		Outputs: []PlanOutput{{WorkKey: wk, Epoch: 1, OutputSHA256: xh("out")}},
		Members: []PlanMember{{
			Key:    MemberKey{WorkKey: wk, Epoch: 1, Kind: MemberWrite, Local: "i1"},
			Write:  BeliefWrite{SpaceID: "sp", Statement: "s", RecordKind: RecordFact, Attribution: AttributionUser, Basis: BasisReported, Status: StatusActive, Evidence: []EvidenceRef{{Span: &SpanRef{EventID: "e", Revision: 1, Start: 0, End: 3}}}},
			Status: PlanStatusActive,
		}},
		Sources: []PlanSource{{ConversationID: "c1", SourceDigest: xh("src")}},
	}
}

func TestWorkKeyDependencies(t *testing.T) {
	cfg := testConfig().ID()
	base := WorkKey("sp", "alice", "c1", "w1", cfg)
	other := testConfig()
	other.TimeBindingSHA256 = xh("other zone")
	cases := []struct {
		name string
		key  string
		same bool
	}{
		{"identical", WorkKey("sp", "alice", "c1", "w1", cfg), true},
		{"space", WorkKey("sp2", "alice", "c1", "w1", cfg), false},
		{"principal", WorkKey("sp", "bob", "c1", "w1", cfg), false},
		{"conversation", WorkKey("sp", "alice", "c2", "w1", cfg), false},
		{"window", WorkKey("sp", "alice", "c1", "w2", cfg), false},
		{"config", WorkKey("sp", "alice", "c1", "w1", testConfig().ID()+"x"), false},
		{"time binding in config id", WorkKey("sp", "alice", "c1", "w1", other.ID()), false},
	}
	for _, c := range cases {
		if (c.key == base) != c.same {
			t.Errorf("%s: same=%v", c.name, c.key == base)
		}
	}
}

func TestConfigIDSensitivity(t *testing.T) {
	base := testConfig()
	mut := map[string]func(*ExtractionConfig){
		"prompt":  func(c *ExtractionConfig) { c.PromptSHA256 = xh("p2") },
		"binding": func(c *ExtractionConfig) { c.TimeBindingSHA256 = "" },
		"profile": func(c *ExtractionConfig) {
			c.RunnerProfile.ModelRevision = "r2"
			c.RunnerProfileID = RunnerProfileDigest(c.RunnerProfile)
		},
		"segment bytes": func(c *ExtractionConfig) { c.SegmentBytes = 8000 },
		"policy":        func(c *ExtractionConfig) { c.ApplyPolicy = "apply-policy/2" },
		"namespace":     func(c *ExtractionConfig) { c.SourceNamespace = "g3-cal" },
	}
	for name, f := range mut {
		c := base
		f(&c)
		if c.ID() == base.ID() {
			t.Errorf("%s did not change the ConfigID", name)
		}
	}
	if base.ID() != testConfig().ID() {
		t.Fatal("ID not deterministic")
	}
}

func TestConfigValidate(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*ExtractionConfig)
		ok   bool
	}{
		{"valid", func(*ExtractionConfig) {}, true},
		{"no binding is valid (zone unknown)", func(c *ExtractionConfig) { c.TimeBindingSHA256 = "" }, true},
		{"version", func(c *ExtractionConfig) { c.Version = "x" }, false},
		{"profile id mismatch", func(c *ExtractionConfig) { c.RunnerProfile.Model = "other" }, false},
		{"bad binding digest", func(c *ExtractionConfig) { c.TimeBindingSHA256 = "zz" }, false},
		{"segment bytes", func(c *ExtractionConfig) { c.SegmentBytes = 0 }, false},
		{"empty namespace", func(c *ExtractionConfig) { c.SourceNamespace = "" }, false},
		{"prompt digest", func(c *ExtractionConfig) { c.PromptSHA256 = "abc" }, false},
	}
	for _, c := range cases {
		cfg := testConfig()
		c.mut(&cfg)
		err := cfg.Validate()
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
		if err != nil && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: error does not wrap ErrInvalid", c.name)
		}
	}
}

func TestTimeBindingValidateAndDigest(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*TimeBinding)
		ok   bool
	}{
		{"valid", func(*TimeBinding) {}, true},
		{"utc", func(b *TimeBinding) { b.Zone = "UTC" }, true},
		{"empty zone", func(b *TimeBinding) { b.Zone = "" }, false},
		{"Local is host state", func(b *TimeBinding) { b.Zone = "Local" }, false},
		{"unknown zone", func(b *TimeBinding) { b.Zone = "Mars/Olympus" }, false},
		{"scope kind", func(b *TimeBinding) { b.ScopeKind = "global" }, false},
		{"version", func(b *TimeBinding) { b.Version = "time-binding/2" }, false},
		{"missing scope id", func(b *TimeBinding) { b.ScopeID = "" }, false},
	}
	for _, c := range cases {
		b := testBinding()
		c.mut(&b)
		if err := b.Validate(); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	a, b := testBinding(), testBinding()
	b.Zone = "Europe/Berlin"
	if a.SHA256() == b.SHA256() {
		t.Fatal("zone does not change the binding digest")
	}
}

func TestWindowKeyIgnoresOrdinalAliasAndZone(t *testing.T) {
	in := WindowKeyInput{SegmentationSpec: xh("spec"), SegmentBytes: 100, WireFormat: WireFormatVersion, ConversationID: "c", ContextID: "x", WireSHA256: xh("w")}
	k0 := ComputeWindowKey(in)
	in.Slices = []WindowKeySlice{}
	if ComputeWindowKey(in) != k0 {
		t.Fatal("nil and empty slices must hash alike")
	}
	in.Slices = []WindowKeySlice{{"e", 1, 0, 0, 5, xh("p")}}
	k1 := ComputeWindowKey(in)
	if k1 == k0 {
		t.Fatal("slices must matter")
	}
	w := WindowRef{Key: k1, Ordinal: 1, Slices: []WindowSlice{{Alias: "a", EventID: "e", EventRevision: 1, End: 5, PartSHA256: xh("p"), Zone: "Europe/Moscow"}}}
	w2 := w
	w2.Ordinal = 9
	w2.Slices = []WindowSlice{{Alias: "other", EventID: "e", EventRevision: 1, End: 5, PartSHA256: xh("p"), Zone: ""}}
	a, b := w.KeySlices(), w2.KeySlices()
	if len(a) != 1 || a[0] != b[0] || a[0] != in.Slices[0] {
		t.Fatalf("key slices %v %v", a, b)
	}
}

func TestSourceAndWindowSetDigests(t *testing.T) {
	m := SourceManifest{Version: ManifestVersion, SpaceID: "sp", ConversationID: "c", ContextID: "x", Provider: "p", Origin: "o", ActiveLeafEventID: "e2",
		Path:  []ManifestEvent{{EventID: "e1", Revision: 1, Role: "user", Zone: "Europe/Moscow", Ordinal: 1}, {EventID: "e2", Revision: 1, ParentEventID: "e1", Role: "assistant", Ordinal: 2}},
		Parts: []ManifestPart{{EventID: "e1", Revision: 1, Kind: "text", TextBytes: 3, TextSHA256: xh("a")}}, ProjectionVersion: VisiblePartsVersion, TimeBindingSHA256: xh("b")}
	d0 := m.ComputeSourceDigest()
	m2 := m
	m2.ProbeSHA256, m2.SourceDigest, m2.WindowSetDigest = xh("p"), "x", "y"
	m2.Windows = []WindowRef{{Key: "k"}}
	if m2.ComputeSourceDigest() != d0 {
		t.Fatal("probe, digests and windows must stay outside SourceDigest")
	}
	cases := map[string]func(*SourceManifest){
		"leaf":    func(m *SourceManifest) { m.ActiveLeafEventID = "e1" },
		"zone":    func(m *SourceManifest) { m.Path[0].Zone = "" },
		"binding": func(m *SourceManifest) { m.TimeBindingSHA256 = xh("c") },
		"part":    func(m *SourceManifest) { m.Parts = nil },
		"revision": func(m *SourceManifest) {
			m.Path = append([]ManifestEvent(nil), m.Path...)
			m.Path[1].Revision = 2
		},
	}
	for name, f := range cases {
		c := m
		c.Path = append([]ManifestEvent(nil), m.Path...)
		f(&c)
		if c.ComputeSourceDigest() == d0 {
			t.Errorf("%s did not change SourceDigest", name)
		}
	}
	// the time of an event is hashed in UTC regardless of the location of the value
	loc := time.FixedZone("x", 3*3600)
	tm := time.Date(2026, 1, 2, 3, 4, 5, 0, loc)
	a, b := m, m
	a.Path = []ManifestEvent{{EventID: "e1", Revision: 1, OccurredAt: &tm}}
	tu := tm.UTC()
	b.Path = []ManifestEvent{{EventID: "e1", Revision: 1, OccurredAt: &tu}}
	if a.ComputeSourceDigest() != b.ComputeSourceDigest() {
		t.Fatal("instant in another location changed the digest")
	}
	ws := []WindowRef{{Key: "k1", WireSHA256: xh("1"), WireBytes: 10}, {Key: "k2", WireSHA256: xh("2"), WireBytes: 20}}
	w0 := ComputeWindowSetDigest(d0, "spec", 100, WireFormatVersion, ws)
	for name, w := range map[string]string{
		"source": ComputeWindowSetDigest(xh("x"), "spec", 100, WireFormatVersion, ws),
		"spec":   ComputeWindowSetDigest(d0, "spec2", 100, WireFormatVersion, ws),
		"bytes":  ComputeWindowSetDigest(d0, "spec", 101, WireFormatVersion, ws),
		"wire":   ComputeWindowSetDigest(d0, "spec", 100, "e1-opus-input-format/2", ws),
		"order":  ComputeWindowSetDigest(d0, "spec", 100, WireFormatVersion, []WindowRef{ws[1], ws[0]}),
		"drop":   ComputeWindowSetDigest(d0, "spec", 100, WireFormatVersion, ws[:1]),
	} {
		if w == w0 {
			t.Errorf("window set digest ignores %s", name)
		}
	}
	ord := []WindowRef{{Key: "k1", Ordinal: 5, WireSHA256: xh("1"), WireBytes: 10}, ws[1]}
	if ComputeWindowSetDigest(d0, "spec", 100, WireFormatVersion, ord) != w0 {
		t.Fatal("ordinal is display only")
	}
}

// ---------------------------------------------------------------------------
// plan identity

// guardWorkKey is the real work key of a window of conversation c1 under the plan fixtures.
func guardWorkKey(window string) string {
	return WorkKey("sp", "alice", "c1", WindowKey(xh(window)), xh("cfg"))
}

func twoWindowPlan() ApplyPlan {
	wa, wb := guardWorkKey("win-a"), guardWorkKey("win-b")
	mk := func(wk, local string, status string) PlanMember {
		return PlanMember{
			Key:   MemberKey{WorkKey: wk, Epoch: 1, Kind: MemberWrite, Local: local},
			Write: BeliefWrite{SpaceID: "sp", Statement: "s " + local, RecordKind: RecordFact, Attribution: AttributionUser, Basis: BasisReported, Status: status, Evidence: []EvidenceRef{{Span: &SpanRef{EventID: "e", Revision: 1, Start: 0, End: 3}}}}, Status: status,
		}
	}
	ra := PlanRetire{Ref: MemoryRef{Kind: RefBelief, ID: "b1", Revision: 1}, ExpectedRevision: 1, Key: MemberKey{WorkKey: xh("old"), Epoch: 1, Kind: MemberRetire, Local: "b1@1"}}
	p := ApplyPlan{
		Version: ApplyPlanVersion, Kind: PlanReplacement, SpaceID: "sp", Principal: "alice", ConfigID: xh("cfg"),
		Outputs: []PlanOutput{{WorkKey: wa, Epoch: 1, OutputSHA256: xh("oa")}, {WorkKey: wb, Epoch: 1, OutputSHA256: xh("ob")}},
		Members: []PlanMember{mk(wa, "i1", PlanStatusActive), mk(wb, "i1", PlanStatusActive)},
		Retire:  []PlanRetire{ra},
		Sources: []PlanSource{{ConversationID: "c1", SourceDigest: xh("src")}}, OwnershipVersion: 4,
	}
	p.SetID = ComputeSetID(p.Outputs, p.Retire)
	return p
}

func TestPlanTwoWindowsSameLocalIDAndRetireChange(t *testing.T) {
	p := twoWindowPlan()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if p.Members[0].Key == p.Members[1].Key {
		t.Fatal("namespaced keys must differ for equal local ids")
	}
	id0, sha0 := ApplyID(p), p.SHA256()
	reqs := map[string]bool{}
	ws, err := p.Materialize()
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		if reqs[w.RequestID] || len(w.RequestID) != 68 {
			t.Fatalf("request ids not unique or wrong size: %q", w.RequestID)
		}
		reqs[w.RequestID] = true
	}
	// only the Retire list changes -> PlanSHA256 and ApplyID change
	q := twoWindowPlan()
	q.Retire = append(q.Retire, PlanRetire{Ref: MemoryRef{Kind: RefBelief, ID: "b2", Revision: 3}, ExpectedRevision: 3, Key: MemberKey{WorkKey: xh("old"), Epoch: 1, Kind: MemberRetire, Local: "b2@3"}})
	q.SetID = ComputeSetID(q.Outputs, q.Retire)
	if q.SHA256() == sha0 || ApplyID(q) == id0 {
		t.Fatal("retire change must change plan sha and apply id")
	}
	// even with an unrefreshed SetID the retire list is inside the hash, and Validate catches the stale set id
	r := twoWindowPlan()
	r.Retire = q.Retire
	if r.SHA256() == sha0 || r.Validate() == nil {
		t.Fatal("stale set id must fail validation and still change the hash")
	}
	// ownership version
	o := twoWindowPlan()
	o.OwnershipVersion = 5
	if o.SHA256() == sha0 {
		t.Fatal("ownership version must change the plan sha")
	}
	// every request id changes with the apply id
	for _, w := range func() []BeliefWrite { x, _ := q.Materialize(); return x }() {
		if reqs[w.RequestID] {
			t.Fatal("request id survived a retire change")
		}
	}
}

func TestPlanHashOrderAndNilInvariance(t *testing.T) {
	p := twoWindowPlan()
	want := p.SHA256()
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 20; i++ {
		q := twoWindowPlan()
		rng.Shuffle(len(q.Outputs), func(a, b int) { q.Outputs[a], q.Outputs[b] = q.Outputs[b], q.Outputs[a] })
		rng.Shuffle(len(q.Members), func(a, b int) { q.Members[a], q.Members[b] = q.Members[b], q.Members[a] })
		if q.SHA256() != want {
			t.Fatal("set order changed the hash")
		}
	}
	q := twoWindowPlan()
	q.Members[0].SupersedesKeys = []MemberKey{}
	q.Members[1].SupersedesKeys = nil
	if q.SHA256() != want {
		t.Fatal("nil and empty SupersedesKeys must hash alike")
	}
	// times are hashed in UTC
	tm := time.Date(2026, 5, 6, 0, 0, 0, 0, time.FixedZone("m", 3*3600))
	a, b := twoWindowPlan(), twoWindowPlan()
	a.Members[0].Write.ValidFrom = &tm
	u := tm.UTC()
	b.Members[0].Write.ValidFrom = &u
	if a.SHA256() != b.SHA256() {
		t.Fatal("equal instants must hash alike")
	}
}

func TestIdentityOrderPlanApplyRequestHasNoCycle(t *testing.T) {
	p := twoWindowPlan()
	sha := p.SHA256()
	id := ApplyID(p)
	ws, err := p.Materialize() // fills RequestID into COPIES of the writes
	if err != nil {
		t.Fatal(err)
	}
	if p.SHA256() != sha || ApplyID(p) != id {
		t.Fatal("materializing changed the plan identity")
	}
	for i, w := range ws {
		if w.RequestID != RequestID(id, p.Canonical().Members[i].Key) {
			t.Fatalf("write %d request id", i)
		}
	}
	// a plan whose member already carries a derived id is rejected: derived ids may not enter the plan
	bad := twoWindowPlan()
	bad.Members[0].Write.RequestID = RequestID(id, bad.Members[0].Key)
	if bad.Validate() == nil {
		t.Fatal("request id inside the plan accepted")
	}
	// RequestID has no job or attempt input; changes with output / work / epoch / retire via the apply id
	k := p.Members[0].Key
	if RequestID(id, k) != RequestID(id, k) {
		t.Fatal("not deterministic")
	}
	otherOut := twoWindowPlan()
	otherOut.Outputs[0].OutputSHA256 = xh("different")
	otherOut.SetID = ComputeSetID(otherOut.Outputs, otherOut.Retire)
	if RequestID(ApplyID(otherOut), k) == RequestID(id, k) {
		t.Fatal("output sha must change the request id")
	}
	k2 := k
	k2.Epoch = 2
	if RequestID(id, k2) == RequestID(id, k) {
		t.Fatal("epoch must change the request id")
	}
	k3 := k
	k3.WorkKey = xh("elsewhere")
	if RequestID(id, k3) == RequestID(id, k) {
		t.Fatal("work key must change the request id")
	}
}

func TestEpochChangesApplyIDEvenWithSameOutput(t *testing.T) {
	e1 := goldenPlan()
	e2 := goldenPlan()
	e2.Outputs[0].Epoch = 2
	e2.Members[0].Key.Epoch = 2
	if e1.SHA256() == e2.SHA256() || ApplyID(e1) == ApplyID(e2) {
		t.Fatal("a new epoch must produce another apply id even with the same output")
	}
	if RequestID(ApplyID(e1), e1.Members[0].Key) == RequestID(ApplyID(e2), e2.Members[0].Key) {
		t.Fatal("request ids collide across epochs")
	}
	if (WorkEpoch{WorkKey: xh("w"), Epoch: 0}).Validate() == nil || (WorkEpoch{WorkKey: "short", Epoch: 1}).Validate() == nil {
		t.Fatal("epoch must be >= 1 and work key 64 hex")
	}
	if (WorkEpoch{WorkKey: xh("w"), Epoch: 7}).Validate() != nil {
		t.Fatal("valid epoch refused")
	}
}

func TestPlanValidateTable(t *testing.T) {
	supersede := func(p *ApplyPlan) { // group with a born-superseded predecessor
		p.Kind = PlanGroup
		a := p.Members[0]
		a.Write.Status, a.Status = StatusSuperseded, PlanStatusSuperseded
		b := a
		b.Key.Local = "i2"
		b.Write.Status, b.Status = StatusActive, PlanStatusActive
		b.SupersedesKeys = []MemberKey{a.Key}
		p.Members = []PlanMember{a, b}
	}
	cases := []struct {
		name string
		base func() ApplyPlan
		mut  func(*ApplyPlan)
		ok   bool
	}{
		{"valid item", goldenPlan, func(*ApplyPlan) {}, true},
		{"valid group born-superseded", goldenPlan, supersede, true},
		{"valid replacement", twoWindowPlan, func(*ApplyPlan) {}, true},
		{"valid retire-only", twoWindowPlan, func(p *ApplyPlan) {
			p.Outputs, p.Members = nil, nil
			p.SetID = ComputeSetID(nil, p.Retire)
		}, true},
		{"replacement without anything", twoWindowPlan, func(p *ApplyPlan) {
			p.Outputs, p.Members, p.Retire = nil, nil, nil
			p.SetID = ComputeSetID(nil, nil)
		}, false},
		{"version", goldenPlan, func(p *ApplyPlan) { p.Version = "apply-plan/2" }, false},
		{"kind", goldenPlan, func(p *ApplyPlan) { p.Kind = "x" }, false},
		{"principal", goldenPlan, func(p *ApplyPlan) { p.Principal = "" }, false},
		{"member without output", goldenPlan, func(p *ApplyPlan) { p.Members[0].Key.Epoch = 2 }, false},
		{"duplicate member", twoWindowPlan, func(p *ApplyPlan) { p.Members[1] = p.Members[0] }, false},
		{"member id set", goldenPlan, func(p *ApplyPlan) { p.Members[0].Write.ID = "b" }, false},
		{"member supersedes set", goldenPlan, func(p *ApplyPlan) {
			p.Members[0].Write.Supersedes = []MemoryRef{{Kind: RefBelief, ID: "x", Revision: 1}}
		}, false},
		{"member acknowledges set", goldenPlan, func(p *ApplyPlan) {
			p.Members[0].Write.Acknowledges = []MemoryRef{{Kind: RefCorrection, ID: "x", Revision: 1}}
		}, false},
		{"status mismatch", goldenPlan, func(p *ApplyPlan) { p.Members[0].Status = PlanStatusSuperseded }, false},
		{"orphan born-superseded", goldenPlan, func(p *ApplyPlan) {
			p.Members[0].Write.Status, p.Members[0].Status = StatusSuperseded, PlanStatusSuperseded
		}, false},
		{"supersedes across works", twoWindowPlan, func(p *ApplyPlan) { p.Members[1].SupersedesKeys = []MemberKey{p.Members[0].Key} }, false},
		{"supersedes self", goldenPlan, func(p *ApplyPlan) { p.Members[0].SupersedesKeys = []MemberKey{p.Members[0].Key} }, false},
		{"supersedes cycle", goldenPlan, func(p *ApplyPlan) {
			supersede(p)
			p.Members[0].SupersedesKeys = []MemberKey{p.Members[1].Key}
		}, false},
		{"item with retire", goldenPlan, func(p *ApplyPlan) { p.Retire = twoWindowPlan().Retire }, false},
		{"item with set id", goldenPlan, func(p *ApplyPlan) { p.SetID = xh("s") }, false},
		{"group with one member", goldenPlan, func(p *ApplyPlan) { p.Kind = PlanGroup }, false},
		{"stale set id", twoWindowPlan, func(p *ApplyPlan) { p.SetID = xh("stale") }, false},
		{"replacement without sources", twoWindowPlan, func(p *ApplyPlan) { p.Sources = nil }, false},
		{"duplicate source", twoWindowPlan, func(p *ApplyPlan) { p.Sources = append(p.Sources, p.Sources[0]) }, false},
		{"retire key local mismatch", twoWindowPlan, func(p *ApplyPlan) {
			p.Retire[0].Key.Local = "other@1"
			p.SetID = ComputeSetID(p.Outputs, p.Retire)
		}, false},
		{"retire head below revision", twoWindowPlan, func(p *ApplyPlan) {
			p.Retire[0].Ref.Revision = 3
			p.Retire[0].Key.Local = "b1@3"
			p.SetID = ComputeSetID(p.Outputs, p.Retire)
		}, false},
		{"duplicate retire", twoWindowPlan, func(p *ApplyPlan) {
			p.Retire = append(p.Retire, p.Retire[0])
			p.SetID = ComputeSetID(p.Outputs, p.Retire)
		}, false},
		{"over 512 writes", twoWindowPlan, func(p *ApplyPlan) {
			for i := 0; i < MaxReplacementWrites; i++ {
				m := p.Members[0]
				m.Key.Local = "n" + string(rune('a'+i%26)) + strings.Repeat("x", i/26)
				p.Members = append(p.Members, m)
			}
		}, false},
		{"invalid write", goldenPlan, func(p *ApplyPlan) { p.Members[0].Write.Statement = "" }, false},
	}
	for _, c := range cases {
		p := c.base()
		c.mut(&p)
		err := p.Validate()
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v", c.name, err)
		}
		if err != nil && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: not ErrInvalid: %v", c.name, err)
		}
	}
}

func TestPlanCanonicalTopologicalOrder(t *testing.T) {
	p := goldenPlan()
	p.Kind = PlanGroup
	wk := p.Outputs[0].WorkKey
	mk := func(local, status string, sup ...string) PlanMember {
		m := goldenPlan().Members[0]
		m.Key.Local = local
		m.Write.Status, m.Status = status, status
		for _, s := range sup {
			m.SupersedesKeys = append(m.SupersedesKeys, MemberKey{WorkKey: wk, Epoch: 1, Kind: MemberWrite, Local: s})
		}
		return m
	}
	// "a" supersedes "z": z must come first although a < z by key
	p.Members = []PlanMember{mk("a", StatusActive, "z"), mk("m", StatusActive), mk("z", StatusSuperseded)}
	got := p.Canonical().Members
	order := []string{got[0].Key.Local, got[1].Key.Local, got[2].Key.Local}
	if strings.Join(order, ",") != "m,z,a" {
		t.Fatalf("topological order %v", order)
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestWorkFences(t *testing.T) {
	a, b := xh("a"), xh("b")
	if a > b {
		a, b = b, a
	}
	outs := []PlanOutput{{WorkKey: a, Epoch: 1}, {WorkKey: b, Epoch: 2}}
	cases := []struct {
		name string
		fs   []WorkFence
		ok   bool
	}{
		{"exact", []WorkFence{{a, 1, 1}, {b, 2, 5}}, true},
		{"missing", []WorkFence{{a, 1, 1}}, false},
		{"extra", []WorkFence{{a, 1, 1}, {b, 2, 5}, {b, 3, 1}}, false},
		{"unsorted", []WorkFence{{b, 2, 5}, {a, 1, 1}}, false},
		{"duplicate", []WorkFence{{a, 1, 1}, {a, 1, 2}}, false},
		{"wrong epoch", []WorkFence{{a, 1, 1}, {b, 1, 5}}, false},
		{"no claim", []WorkFence{{a, 1, 0}, {b, 2, 5}}, false},
	}
	for _, c := range cases {
		if err := CheckWorkFences(c.fs, outs); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if err := CheckWorkFences(nil, nil); err != nil {
		t.Fatal("retire-only has no fences:", err)
	}
	if WorkFencesSHA256([]WorkFence{}) != WorkFencesSHA256(nil) {
		t.Fatal("nil and empty fences must hash alike")
	}
	if WorkFencesSHA256([]WorkFence{{a, 1, 1}}) == WorkFencesSHA256([]WorkFence{{a, 1, 2}}) {
		t.Fatal("claim seq must be in the audit hash")
	}
	// fences never enter plan identity
	p := goldenPlan()
	h := p.SHA256()
	_ = WorkFencesSHA256([]WorkFence{{p.Outputs[0].WorkKey, 1, 9}})
	if p.SHA256() != h {
		t.Fatal("plan hash moved")
	}
}

// ---------------------------------------------------------------------------
// guards

func goodSetGuard() SetGuard {
	p := twoWindowPlan()
	return SetGuard{SpaceID: "sp", Principal: "alice", ConfigID: p.ConfigID, SetID: p.SetID, OwnershipVersion: 4,
		Sources: []SourceConfirm{{ConversationID: "c1", SourceDigest: xh("src"), Status: ReadOK}},
		Retire:  []OwnedCAS{{Ref: p.Retire[0].Ref, ExpectedRevision: 1}}}
}

func goodParts(p ApplyPlan) []JobGuard {
	var out []JobGuard
	for _, o := range p.Outputs {
		win := "win-a"
		if o.WorkKey == guardWorkKey("win-b") {
			win = "win-b"
		}
		out = append(out, JobGuard{SpaceID: "sp", Principal: "alice", ConversationID: "c1", WorkKey: o.WorkKey, Epoch: o.Epoch, SourceDigest: xh("src"), WindowSetDigest: xh("ws"), WindowKey: WindowKey(xh(win))})
	}
	return out
}

func TestSetGuardValidate(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*SetGuard)
		ok   bool
	}{
		{"valid", func(*SetGuard) {}, true},
		{"gone is authoritative", func(g *SetGuard) { g.Sources[0].Status = ReadGone; g.Sources[0].SourceDigest = "" }, true},
		{"tombstoned", func(g *SetGuard) { g.Sources[0].Status = ReadTombstoned }, true},
		{"empty source list does not permit archiving", func(g *SetGuard) { g.Sources = nil }, false},
		{"denied source", func(g *SetGuard) { g.Sources[0].Status = ReadDenied }, false},
		{"unavailable source", func(g *SetGuard) { g.Sources[0].Status = ReadUnavailable }, false},
		{"ok without digest", func(g *SetGuard) { g.Sources[0].SourceDigest = "" }, false},
		{"duplicate source", func(g *SetGuard) { g.Sources = append(g.Sources, g.Sources[0]) }, false},
		{"principal", func(g *SetGuard) { g.Principal = "" }, false},
		{"negative ownership", func(g *SetGuard) { g.OwnershipVersion = -1 }, false},
		{"retire head below revision", func(g *SetGuard) { g.Retire[0].ExpectedRevision = 0 }, false},
	}
	for _, c := range cases {
		g := goodSetGuard()
		c.mut(&g)
		if err := g.Validate(); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestGuardHashesAreCanonical(t *testing.T) {
	g := goodSetGuard()
	g.Sources = append(g.Sources, SourceConfirm{ConversationID: "c0", SourceDigest: xh("z"), Status: ReadOK})
	h := g.SHA256()
	r := g
	r.Sources = []SourceConfirm{g.Sources[1], g.Sources[0]}
	if r.SHA256() != h {
		t.Fatal("set guard source order changed the hash")
	}
	a := JobGuard{WorkKey: xh("w"), Epoch: 1, CorrectionsSeen: []string{"c2", "c1"}, Sources: []GuardSource{{EventID: "e", Revision: 1}}}
	b := a
	b.CorrectionsSeen = []string{"c1", "c2"}
	b.Sources = []GuardSource{{EventID: "e", Revision: 1, PartSHA256: []string{}}}
	if a.SHA256() != b.SHA256() {
		t.Fatal("corrections order / nil part list changed the guard hash")
	}
	b.CorpusWM, b.ControlWM, b.MemoryWM = 1, 2, 3
	if a.SHA256() != b.SHA256() {
		t.Fatal("audit watermarks must not be part of the guard hash")
	}
	b.Epoch = 2
	if a.SHA256() == b.SHA256() {
		t.Fatal("epoch must be in the guard")
	}
	p := twoWindowPlan()
	ag := ApplyGuard{Parts: goodParts(p), Set: goodSetGuard()}
	ag2 := ApplyGuard{Parts: []JobGuard{ag.Parts[1], ag.Parts[0]}, Set: goodSetGuard()}
	if ag.SHA256() != ag2.SHA256() {
		t.Fatal("parts order changed the apply guard hash")
	}
	ag3 := ApplyGuard{Parts: ag.Parts, Set: g}
	if ag3.SHA256() == ag.SHA256() {
		t.Fatal("set guard must be in the apply guard hash")
	}
}

func TestApplyGuardCompatibility(t *testing.T) {
	p := twoWindowPlan()
	cases := []struct {
		name string
		mut  func(*ApplyGuard)
		ok   bool
	}{
		{"compatible", func(*ApplyGuard) {}, true},
		{"set id", func(g *ApplyGuard) { g.Set.SetID = xh("other") }, false},
		{"ownership version differs", func(g *ApplyGuard) { g.Set.OwnershipVersion = 9 }, false},
		{"missing part", func(g *ApplyGuard) { g.Parts = g.Parts[:1] }, false},
		{"part for another epoch", func(g *ApplyGuard) { g.Parts[0].Epoch = 2 }, false},
		{"part principal", func(g *ApplyGuard) { g.Parts[1].Principal = "bob" }, false},
		{"part source digest not in plan", func(g *ApplyGuard) { g.Parts[1].SourceDigest = xh("else") }, false},
		{"part without window set digest", func(g *ApplyGuard) { g.Parts[0].WindowSetDigest = "" }, false},
		{"retire head differs", func(g *ApplyGuard) { g.Set.Retire[0].ExpectedRevision = 2 }, false},
		{"retire missing", func(g *ApplyGuard) { g.Set.Retire = nil }, false},
		{"empty sources", func(g *ApplyGuard) { g.Set.Sources = nil }, false},
	}
	for _, c := range cases {
		g := ApplyGuard{Parts: goodParts(p), Set: goodSetGuard()}
		c.mut(&g)
		err := g.CheckCompatible(p)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// retire-only: no parts, but the full set guard is still required
	ro := twoWindowPlan()
	ro.Outputs, ro.Members = nil, nil
	ro.SetID = ComputeSetID(nil, ro.Retire)
	sg := goodSetGuard()
	sg.SetID = ro.SetID
	if err := (ApplyGuard{Set: sg}).CheckCompatible(ro); err != nil {
		t.Fatal(err)
	}
	sg.Sources = nil
	if err := (ApplyGuard{Set: sg}).CheckCompatible(ro); err == nil {
		t.Fatal("retire-only with an empty source list must not pass")
	}
	var se *StaleError
	err := (ApplyGuard{Set: SetGuard{SpaceID: "sp", Principal: "alice", ConfigID: ro.ConfigID, SetID: xh("z"), Sources: goodSetGuard().Sources}}).CheckCompatible(ro)
	if !errors.As(err, &se) || se.Reason != ReasonHeldGuardIncompatible || !errors.Is(err, ErrStale) {
		t.Fatalf("incompatible guard error %v", err)
	}
}

// ---------------------------------------------------------------------------
// progress, proofs, store records

func TestProgressResolvedHoleAndAdvance(t *testing.T) {
	cases := []struct {
		name     string
		p        WindowProgress
		resolved bool
	}{
		{"applied active", WindowProgress{State: WorkApplied, Install: InstallActive}, true},
		{"empty applied active", WindowProgress{State: WorkEmptyApplied, Install: InstallActive}, true},
		{"applied archived (A->B->A)", WindowProgress{State: WorkApplied, Install: InstallArchived}, false},
		{"applied moved", WindowProgress{State: WorkApplied, Install: InstallMoved}, false},
		{"applied quarantined", WindowProgress{State: WorkApplied, Install: InstallQuarantined}, false},
		{"applied orphaned", WindowProgress{State: WorkApplied, Install: InstallOrphaned}, false},
		{"applied but nothing installed", WindowProgress{State: WorkApplied}, false},
		{"rejected_all", WindowProgress{State: WorkRejectedAll, Install: InstallActive}, false},
		{"unknown", WindowProgress{State: WorkUnknown}, false},
		{"mapped", WindowProgress{State: WorkMapped}, false},
		{"held", WindowProgress{State: WorkHeld}, false},
		{"stale", WindowProgress{State: WorkStale}, false},
	}
	for _, c := range cases {
		if c.p.Resolved() != c.resolved || c.p.Hole() == c.resolved {
			t.Errorf("%s: resolved=%v", c.name, c.p.Resolved())
		}
	}
	ok := WindowProgress{State: WorkApplied, Install: InstallActive}
	hole := WindowProgress{State: WorkUnknown}
	cp := ConversationProgress{ObservedManifest: xh("m"), SourceStatus: ReadOK, Windows: []WindowProgress{ok, hole, ok}}
	if cp.Holes() != 1 || cp.CanAdvanceApplied() {
		t.Fatal("a later success must not advance past an earlier hole")
	}
	cp.Windows[1] = ok
	if !cp.CanAdvanceApplied() {
		t.Fatal("no hole must advance")
	}
	for _, st := range []ReadStatus{ReadDenied, ReadGone, ReadTombstoned, ReadUnavailable} {
		cp.SourceStatus = st
		if cp.CanAdvanceApplied() {
			t.Errorf("status %s must not advance applied", st)
		}
	}
	cp.SourceStatus = ReadOK
	cp.ObservedManifest = ""
	if cp.CanAdvanceApplied() {
		t.Fatal("nothing observed")
	}
}

func TestReactivationProofProven(t *testing.T) {
	good := ReactivationProof{SeedFrom: WorkEpoch{WorkKey: xh("w"), Epoch: 1}, ApplyID: xh("a"), OutputSHA256: xh("o"),
		ArchivedByReplacement: true, NoLaterMovement: true, SameInputs: true, DependenciesAuthorized: true}
	if !good.Proven() {
		t.Fatal("complete proof refused")
	}
	for name, f := range map[string]func(*ReactivationProof){
		"not archived by replacement": func(p *ReactivationProof) { p.ArchivedByReplacement = false },
		"later movement":              func(p *ReactivationProof) { p.NoLaterMovement = false },
		"inputs differ":               func(p *ReactivationProof) { p.SameInputs = false },
		"dependencies":                func(p *ReactivationProof) { p.DependenciesAuthorized = false },
		"no apply id":                 func(p *ReactivationProof) { p.ApplyID = "" },
		"no output sha":               func(p *ReactivationProof) { p.OutputSHA256 = "" },
		"bad seed epoch":              func(p *ReactivationProof) { p.SeedFrom.Epoch = 0 },
	} {
		p := good
		f(&p)
		if p.Proven() {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestBudgetValidateAndAdmit(t *testing.T) {
	sub := BudgetLimits{Mode: BudgetSubscription, MaxCalls: Cap(10), MaxCallsPerWork: 2, MaxUnknownAttempts: Cap(3)}
	met := BudgetLimits{Mode: BudgetMetered, MaxMeteredPico: Cap(1000), MaxCallsPerWork: 2}
	for name, c := range map[string]struct {
		l  BudgetLimits
		ok bool
	}{
		"subscription":     {sub, true},
		"metered":          {met, true},
		"mode":             {BudgetLimits{Mode: "x", MaxCalls: Cap(1), MaxCallsPerWork: 1}, false},
		"sub no calls":     {BudgetLimits{Mode: BudgetSubscription, MaxCallsPerWork: 1}, false},
		"met no cap":       {BudgetLimits{Mode: BudgetMetered, MaxCallsPerWork: 1}, false},
		"negative":         {BudgetLimits{Mode: BudgetSubscription, MaxCalls: Cap(1), MaxCallsPerWork: 1, MaxUnknownAttempts: Cap(-1)}, false},
		"zero call cap":    {BudgetLimits{Mode: BudgetSubscription, MaxCalls: Cap(0), MaxCallsPerWork: 1}, false},
		"zero usd cap":     {BudgetLimits{Mode: BudgetMetered, MaxMeteredPico: Cap(0), MaxCallsPerWork: 1}, false},
		"negative usd cap": {BudgetLimits{Mode: BudgetMetered, MaxMeteredPico: Cap(-1), MaxCallsPerWork: 1}, false},
		"zero unknown cap": {BudgetLimits{Mode: BudgetSubscription, MaxCalls: Cap(1), MaxCallsPerWork: 1, MaxUnknownAttempts: Cap(0)}, false},
		"zero per work":    {BudgetLimits{Mode: BudgetSubscription, MaxCalls: Cap(1)}, false},
		"usd in sub":       {BudgetLimits{Mode: BudgetSubscription, MaxCalls: Cap(1), MaxMeteredPico: Cap(1), MaxCallsPerWork: 1}, false},
		"calls in met":     {BudgetLimits{Mode: BudgetMetered, MaxMeteredPico: Cap(1), MaxCalls: Cap(1), MaxCallsPerWork: 1}, false},
		"nil unknown cap":  {BudgetLimits{Mode: BudgetSubscription, MaxCalls: Cap(1), MaxCallsPerWork: 1}, true},
	} {
		if err := c.l.Validate(); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	cases := []struct {
		name  string
		l     BudgetLimits
		t     LedgerTotals
		calls int
		price bool
		res   int64
		want  ReasonCode
	}{
		{"subscription admits without price", sub, LedgerTotals{SubscriptionCalls: 3}, 0, false, 0, ""},
		{"resume sums the whole ledger", sub, LedgerTotals{SubscriptionCalls: 10}, 0, false, 0, ReasonBudgetExhausted},
		{"per work cap", sub, LedgerTotals{}, 2, false, 0, ReasonBudgetExhausted},
		{"unknown attempts cap", sub, LedgerTotals{UnknownAttempts: 3}, 0, false, 0, ReasonBudgetExhausted},
		{"metered without price fails closed", met, LedgerTotals{}, 0, false, 10, ReasonBudgetUnknown},
		{"metered admits within cap", met, LedgerTotals{MeteredPicoUSD: 500}, 0, true, 400, ""},
		{"metered open reserves count", met, LedgerTotals{MeteredPicoUSD: 500, OpenReservedPico: 300}, 0, true, 300, ReasonBudgetExhausted},
		{"unknown reserve is not released", met, LedgerTotals{UnknownReservedPico: 900}, 0, true, 200, ReasonBudgetExhausted},
		{"invalid limits fail closed", BudgetLimits{}, LedgerTotals{}, 0, true, 0, ReasonBudgetUnknown},
		{"nil unknown cap is unlimited", BudgetLimits{Mode: BudgetSubscription, MaxCalls: Cap(10), MaxCallsPerWork: 2}, LedgerTotals{UnknownAttempts: 1 << 40}, 0, false, 0, ""},
		{"zero call cap fails closed", BudgetLimits{Mode: BudgetSubscription, MaxCalls: Cap(0), MaxCallsPerWork: 2}, LedgerTotals{}, 0, false, 0, ReasonBudgetUnknown},
		{"negative reserve fails closed", met, LedgerTotals{}, 0, true, -1, ReasonBudgetUnknown},
	}
	for _, c := range cases {
		if got := c.l.Admit(c.t, c.calls, c.price, c.res); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestReconcileRequestValidate(t *testing.T) {
	one := int64(5)
	neg := int64(-1)
	base := ReconcileRequest{OperationID: "op1", LedgerID: "l", AttemptID: "a", ExpectedKind: LedgerUnknown, ExpectedSeq: 7, Decision: ReconcileKnownCost, MeteredPicoUSD: &one, Reason: "invoice"}
	cases := []struct {
		name string
		mut  func(*ReconcileRequest)
		ok   bool
	}{
		{"known cost", func(*ReconcileRequest) {}, true},
		{"no call", func(r *ReconcileRequest) { r.Decision, r.MeteredPicoUSD = ReconcileNoCall, nil }, true},
		{"no call with cost", func(r *ReconcileRequest) { r.Decision = ReconcileNoCall }, false},
		{"still unknown", func(r *ReconcileRequest) { r.Decision, r.MeteredPicoUSD = ReconcileStillUnknown, nil }, true},
		{"still unknown with cost", func(r *ReconcileRequest) { r.Decision = ReconcileStillUnknown }, false},
		{"known cost without cost", func(r *ReconcileRequest) { r.MeteredPicoUSD = nil }, false},
		{"negative cost", func(r *ReconcileRequest) { r.MeteredPicoUSD = &neg }, false},
		{"no operation id", func(r *ReconcileRequest) { r.OperationID = "" }, false},
		{"no expected seq", func(r *ReconcileRequest) { r.ExpectedSeq = 0 }, false},
		{"no reason", func(r *ReconcileRequest) { r.Reason = "" }, false},
		{"decision", func(r *ReconcileRequest) { r.Decision = "x" }, false},
	}
	for _, c := range cases {
		r := base
		c.mut(&r)
		if err := r.Validate(); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestRecordsValidate(t *testing.T) {
	cfg := testConfig()
	js := JobSpec{SpaceID: "sp", Principal: "alice", Config: cfg, ConfigID: cfg.ID(), LedgerID: "l1", Budget: BudgetLimits{Mode: BudgetSubscription, MaxCalls: Cap(5), MaxCallsPerWork: 2}}
	if err := js.Validate(); err != nil {
		t.Fatal(err)
	}
	m := js
	m.Budget = BudgetLimits{Mode: BudgetMetered, MaxMeteredPico: Cap(1), MaxCallsPerWork: 1}
	if m.Validate() == nil {
		t.Fatal("metered job without a price table accepted")
	}
	m.PriceTableID = "prices-1"
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := js
	bad.ConfigID = xh("x")
	if bad.Validate() == nil {
		t.Fatal("config id mismatch accepted")
	}
	wk := ComputeWindowKey(WindowKeyInput{ConversationID: "c"})
	ws := WorkSpec{WorkKey: WorkKey("sp", "alice", "c", wk, cfg.ID()), SpaceID: "sp", Principal: "alice", ConversationID: "c", WindowKey: wk, ConfigID: cfg.ID(), Ordinal: 3}
	if err := ws.Validate(); err != nil {
		t.Fatal(err)
	}
	ws.Principal = "bob"
	if ws.Validate() == nil {
		t.Fatal("work key derived for another principal accepted")
	}
	ws.Principal = "alice"
	ws.Ordinal = 9
	if err := ws.Validate(); err != nil {
		t.Fatal("ordinal must not matter")
	}
	body := []byte(`{"schema_version":"extraction-output/1","items":[]}`)
	sum := sha256.Sum256(body)
	so := SelectedOutput{WorkEpoch: WorkEpoch{WorkKey: xh("w"), Epoch: 1}, AttemptID: "a", OutputSHA256: hex.EncodeToString(sum[:]), SchemaVersion: "extraction-output/1", Bytes: body}
	if err := so.Verify(); err != nil {
		t.Fatal(err)
	}
	so.Bytes = append([]byte(nil), body...)
	so.Bytes[0] = ' '
	if so.Verify() == nil {
		t.Fatal("tampered output accepted")
	}
	a := ArtifactBlob{SourceDeps: []ArtifactRoot{{"source_event", "e2"}, {"source_event", "e1"}}}
	b := ArtifactBlob{SourceDeps: []ArtifactRoot{{"source_event", "e1"}, {"source_event", "e2"}}}
	c := ArtifactBlob{SourceDeps: []ArtifactRoot{{"source_event", "e1"}}}
	if a.SourceDepsSHA256() != b.SourceDepsSHA256() || a.SourceDepsSHA256() == c.SourceDepsSHA256() {
		t.Fatal("dependency set digest must be order-free and complete")
	}
	if len(a.SourceDeps) != 2 || a.SourceDeps[0].ID != "e2" {
		t.Fatal("digest sorted the caller's slice")
	}
}

func TestStaleErrorAndReasonCodes(t *testing.T) {
	err := error(&StaleError{Reason: ReasonGuardCorrectionNew})
	var se *StaleError
	if !errors.Is(err, ErrStale) || !errors.As(err, &se) || se.Reason != "guard_correction_new" {
		t.Fatal("stale error contract")
	}
	if errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalid) {
		t.Fatal("stale must not look like conflict/invalid")
	}
	seen := map[ReasonCode]bool{}
	for _, r := range []ReasonCode{
		ReasonSchemaInvalid, ReasonWindowEmptyOK, ReasonWindowFailed, ReasonWindowUnknown, ReasonWindowCancelled, ReasonConfigMismatch, ReasonFingerprintMismatch,
		ReasonItemDuplicateID, ReasonItemUnknownAlias, ReasonQuoteNotFound, ReasonQuoteAmbiguous, ReasonEvidenceUnresolved, ReasonActorRoleMismatch,
		ReasonStatementInvalid, ReasonScopeInvalid, ReasonTimeInvalid, ReasonSupersedesUnknownID, ReasonSupersedesForwardRef, ReasonSupersedesPredecessorRejected,
		ReasonWriteValidateFailed, ReasonItemDenied, ReasonItemDeleted, ReasonTimeAnchorUnknown, ReasonTimeAnchorBound, ReasonTimeZoneUnknown, ReasonLangDropped, ReasonForcedCandidate,
		ReasonAllItemsRejected, ReasonEmptyApplied, ReasonGuardSourceChanged, ReasonGuardSourceDenied, ReasonGuardPathChanged, ReasonGuardCorrectionNew,
		ReasonGuardTargetMoved, ReasonGuardQuarantined, ReasonGuardAuthRevoked, ReasonGuardSetChanged, ReasonFenceLost, ReasonApplyFenceLost,
		ReasonHeldReplacementIncomplete, ReasonHeldMappingFailures, ReasonHeldProtectedOwned, ReasonHeldPolicyDisabled, ReasonHeldTooLarge, ReasonHeldGuardIncompatible,
		ReasonHeldGroupForcedCandidate, ReasonHeldSourceDenied, ReasonHeldSourceUnconfirmed, ReasonHeldReactivationUnproven, ReasonHeldInstallationIncomplete,
		ReasonOrphanedActive, ReasonReactivated, ReasonSourceGone, ReasonSourceTombstoned, ReasonGroupOutcomeIncompatible, ReasonReuseCompleted, ReasonDiscardedDup,
		ReasonLateUnselected, ReasonSupersededEpoch, ReasonBudgetExhausted, ReasonBudgetUnknown, ReasonLeaseLost, ReasonCommitUnknown, ReasonRequestConflict,
		ReasonApplyPartial, ReasonRawUnavailable,
	} {
		if r == "" || seen[r] {
			t.Fatalf("empty or duplicate reason code %q", r)
		}
		seen[r] = true
	}
	if len(seen) != 66 {
		t.Fatalf("reason code count %d, want the 66 of RFC-014 §10", len(seen))
	}
}

func TestOwnedWindowProtected(t *testing.T) {
	for in, want := range map[string]bool{InstallActive: false, InstallArchived: false, InstallOrphaned: false, "": false,
		InstallProtected: true, InstallProtectedPartial: true, InstallMoved: true, InstallQuarantined: true} {
		if (OwnedWindow{Install: in}).Protected() != want {
			t.Errorf("install %q", in)
		}
	}
}

// ---------------------------------------------------------------------------
// P2.0 review findings (R1, R4, C1)

func TestApplyGuardBindsConversations(t *testing.T) {
	p := twoWindowPlan()
	cases := []struct {
		name string
		mut  func(*ApplyGuard)
	}{
		{"foreign conversation source", func(g *ApplyGuard) {
			g.Set.Sources = []SourceConfirm{{ConversationID: "unrelated", SourceDigest: xh("src"), Status: ReadOK}}
		}},
		{"same conversation, other digest", func(g *ApplyGuard) { g.Set.Sources[0].SourceDigest = xh("other") }},
		{"extra source confirmation", func(g *ApplyGuard) {
			g.Set.Sources = append(g.Set.Sources, SourceConfirm{ConversationID: "c2", SourceDigest: xh("src"), Status: ReadOK})
		}},
		{"missing source confirmation", func(g *ApplyGuard) { g.Set.Sources = nil }},
		{"part of another conversation", func(g *ApplyGuard) { g.Parts[0].ConversationID = "c2" }},
		{"part without conversation", func(g *ApplyGuard) { g.Parts[0].ConversationID = "" }},
		{"part window does not give the work key", func(g *ApplyGuard) { g.Parts[0].WindowKey = WindowKey(xh("elsewhere")) }},
		{"terminal source cannot authorize an output", func(g *ApplyGuard) { g.Set.Sources[0].Status = ReadGone }},
	}
	for _, c := range cases {
		g := ApplyGuard{Parts: goodParts(p), Set: goodSetGuard()}
		c.mut(&g)
		if err := g.CheckCompatible(p); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
	// retire-only: a terminal confirmation of the retired conversation is exactly what is allowed
	ro := twoWindowPlan()
	ro.Outputs, ro.Members = nil, nil
	ro.SetID = ComputeSetID(nil, ro.Retire)
	sg := goodSetGuard()
	sg.SetID = ro.SetID
	sg.Sources[0].Status = ReadTombstoned
	if err := (ApplyGuard{Set: sg}).CheckCompatible(ro); err != nil {
		t.Fatalf("retire-only terminal: %v", err)
	}
	sg.Sources[0].SourceDigest = xh("else")
	if err := (ApplyGuard{Set: sg}).CheckCompatible(ro); err == nil {
		t.Fatal("terminal confirmation with a conflicting digest accepted")
	}
	// conversation is part of the guard hash
	a := JobGuard{WorkKey: xh("w"), Epoch: 1, ConversationID: "c1"}
	b := a
	b.ConversationID = "c2"
	if a.SHA256() == b.SHA256() {
		t.Fatal("conversation must be in the job guard")
	}
}

func uninstallPlan(t *testing.T) (ApplyPlan, ApplyGuard) {
	t.Helper()
	cfg := xh("cfg")
	wk := WorkKey("sp", "alice", "c1", WindowKey(xh("empty-win")), cfg)
	u := PlanUninstall{ConversationID: "c1", WindowKey: xh("empty-win"), WorkKey: wk, Epoch: 1, ConfigID: cfg}
	p := ApplyPlan{Version: ApplyPlanVersion, Kind: PlanReplacement, SpaceID: "sp", Principal: "alice", ConfigID: cfg,
		Uninstall: []PlanUninstall{u}, Sources: []PlanSource{{ConversationID: "c1", SourceDigest: xh("src")}}, OwnershipVersion: 3}
	p.SetID = ComputeSetID(nil, nil, u)
	g := ApplyGuard{Set: SetGuard{SpaceID: "sp", Principal: "alice", ConfigID: cfg, SetID: p.SetID, OwnershipVersion: 3,
		Sources:   []SourceConfirm{{ConversationID: "c1", SourceDigest: xh("src"), Status: ReadGone}},
		Uninstall: []WorkEpoch{{WorkKey: wk, Epoch: 1}}}}
	return p, g
}

func TestUninstallOnlyPlan(t *testing.T) {
	p, g := uninstallPlan(t)
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := g.CheckCompatible(p); err != nil {
		t.Fatal(err)
	}
	// identity and guard cover the uninstall
	q, _ := uninstallPlan(t)
	q.Uninstall[0].Epoch = 2
	q.SetID = ComputeSetID(nil, nil, q.Uninstall...)
	if q.SHA256() == p.SHA256() || q.SetID == p.SetID {
		t.Fatal("uninstall must be in the plan sha and set id")
	}
	bad := map[string]func(*ApplyPlan){
		"nothing at all": func(p *ApplyPlan) { p.Uninstall = nil; p.SetID = ComputeSetID(nil, nil) },
		"foreign work key": func(p *ApplyPlan) {
			p.Uninstall[0].WorkKey = xh("else")
			p.SetID = ComputeSetID(nil, nil, p.Uninstall...)
		},
		"unsourced conversation": func(p *ApplyPlan) {
			p.Uninstall[0].ConversationID = "c9"
			p.SetID = ComputeSetID(nil, nil, p.Uninstall...)
		},
		"duplicate": func(p *ApplyPlan) {
			p.Uninstall = append(p.Uninstall, p.Uninstall[0])
			p.SetID = ComputeSetID(nil, nil, p.Uninstall...)
		},
		"empty config id": func(p *ApplyPlan) {
			p.Uninstall[0].ConfigID = ""
			p.SetID = ComputeSetID(nil, nil, p.Uninstall...)
		},
		"malformed config id": func(p *ApplyPlan) {
			p.Uninstall[0].ConfigID = "zz"
			p.SetID = ComputeSetID(nil, nil, p.Uninstall...)
		},
		"mismatched config id": func(p *ApplyPlan) {
			p.Uninstall[0].ConfigID = xh("other-cfg")
			p.SetID = ComputeSetID(nil, nil, p.Uninstall...)
		},
		"stale set id":             func(p *ApplyPlan) { p.SetID = ComputeSetID(nil, nil) },
		"item plan with uninstall": func(p *ApplyPlan) { p.Kind = PlanItem },
	}
	for name, f := range bad {
		x, _ := uninstallPlan(t)
		f(&x)
		if x.Validate() == nil {
			t.Errorf("%s: validated", name)
		}
	}
	g2 := g
	g2.Set.Uninstall = nil
	if g2.CheckCompatible(p) == nil {
		t.Fatal("guard without the uninstall accepted")
	}
	g3 := g
	g3.Set.Uninstall = []WorkEpoch{{WorkKey: g.Set.Uninstall[0].WorkKey, Epoch: 2}}
	if g3.CheckCompatible(p) == nil {
		t.Fatal("guard for another installation epoch accepted")
	}
}

func TestBudgetRejectsInvalidAndOverflowingTotals(t *testing.T) {
	met := BudgetLimits{Mode: BudgetMetered, MaxMeteredPico: Cap(100), MaxCallsPerWork: 2}
	sub := BudgetLimits{Mode: BudgetSubscription, MaxCalls: Cap(10), MaxCallsPerWork: 2, MaxUnknownAttempts: Cap(3)}
	for name, c := range map[string]struct {
		l    BudgetLimits
		t    LedgerTotals
		res  int64
		want ReasonCode
	}{
		"negative metered":           {met, LedgerTotals{MeteredPicoUSD: -1}, 1, ReasonBudgetUnknown},
		"negative calls":             {sub, LedgerTotals{SubscriptionCalls: -1}, 0, ReasonBudgetUnknown},
		"negative unknown attempts":  {sub, LedgerTotals{UnknownAttempts: -1}, 0, ReasonBudgetUnknown},
		"negative open reserve":      {met, LedgerTotals{OpenReservedPico: -5}, 1, ReasonBudgetUnknown},
		"negative unknown reserve":   {met, LedgerTotals{UnknownReservedPico: -5}, 1, ReasonBudgetUnknown},
		"sum of positives wraps":     {met, LedgerTotals{MeteredPicoUSD: math.MaxInt64, OpenReservedPico: math.MaxInt64}, 1, ReasonBudgetExhausted},
		"reserve wraps":              {met, LedgerTotals{MeteredPicoUSD: 50}, math.MaxInt64, ReasonBudgetExhausted},
		"calls at MaxInt64":          {sub, LedgerTotals{SubscriptionCalls: math.MaxInt64}, 0, ReasonBudgetExhausted},
		"exactly at the metered cap": {met, LedgerTotals{MeteredPicoUSD: 60}, 40, ""},
		"one over the metered cap":   {met, LedgerTotals{MeteredPicoUSD: 60}, 41, ReasonBudgetExhausted},
	} {
		if got := c.l.Admit(c.t, 0, true, c.res); got != c.want {
			t.Errorf("%s: got %q want %q", name, got, c.want)
		}
	}
}

func TestUninstallOfPriorConfigNonEmptyWindow(t *testing.T) {
	a, b := xh("cfg-a"), xh("cfg-b")
	win := xh("win")
	wa := WorkKey("sp", "alice", "c1", WindowKey(win), a)
	ref := MemoryRef{Kind: RefBelief, ID: "b1", Revision: 1}
	ret := PlanRetire{Ref: ref, ExpectedRevision: 1, Key: MemberKey{WorkKey: wa, Epoch: 1, Kind: MemberRetire, Local: RetireLocal(ref)}}
	u := PlanUninstall{ConversationID: "c1", WindowKey: win, WorkKey: wa, Epoch: 1, ConfigID: a}
	p := ApplyPlan{Version: ApplyPlanVersion, Kind: PlanReplacement, SpaceID: "sp", Principal: "alice", ConfigID: b,
		Retire: []PlanRetire{ret}, Uninstall: []PlanUninstall{u}, Sources: []PlanSource{{ConversationID: "c1", SourceDigest: xh("src")}}, OwnershipVersion: 3}
	p.SetID = ComputeSetID(nil, p.Retire, u)
	if err := p.Validate(); err != nil {
		t.Fatalf("prior-config uninstall with a retire row owned by A: %v", err)
	}
	// the old config is mandatory and must reproduce the work key
	for name, cfg := range map[string]string{"empty": "", "malformed": "not-a-sha", "uppercase": strings.ToUpper(a), "mismatched (plan config)": b, "mismatched (other)": xh("cfg-c")} {
		q := p
		q.Uninstall = []PlanUninstall{u}
		q.Uninstall[0].ConfigID = cfg
		q.SetID = ComputeSetID(nil, q.Retire, q.Uninstall...)
		if q.Validate() == nil {
			t.Errorf("%s ConfigID on an uninstall validated", name)
		}
	}
}

func TestBudgetLimitsEqualDistinguishesNilFromValue(t *testing.T) {
	a := BudgetLimits{Mode: BudgetSubscription, MaxCalls: Cap(5), MaxCallsPerWork: 2}
	b := a
	b.MaxCalls = Cap(5)
	if !a.Equal(b) {
		t.Fatal("equal values must match by value, not pointer")
	}
	b.MaxUnknownAttempts = Cap(1)
	if a.Equal(b) || b.Equal(a) {
		t.Fatal("nil vs set unknown cap must differ")
	}
	if a.Equal(BudgetLimits{Mode: BudgetSubscription, MaxCalls: Cap(0), MaxCallsPerWork: 2}) {
		t.Fatal("nil must not equal zero")
	}
}
