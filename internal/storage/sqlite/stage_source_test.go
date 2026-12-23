package sqlite

// E01 and E02: authorized manifest/slice reads and the metadata scan.

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
)

func TestE01ManifestActivePathAndVisibleParts(t *testing.T) {
	f := newSFX(t)
	m, st, err := f.s.ReadManifest(f.ctx, pa, "a", "sc")
	if err != nil || st != model.ReadOK {
		t.Fatalf("ReadManifest: %s %v", st, err)
	}
	var path []string
	for _, e := range m.Path {
		path = append(path, e.EventID)
	}
	if strings.Join(path, ",") != "a/n1,a/n2,a/n3,a/n4" {
		t.Fatalf("active path %v (branch must not appear)", path)
	}
	roles := map[string]string{}
	for _, e := range m.Path {
		roles[e.EventID] = e.Role
	}
	if roles["a/n1"] != "user" || roles["a/n2"] != "assistant" || roles["a/n3"] != "tool" {
		t.Fatalf("roles %v", roles)
	}
	if m.Path[0].Speaker == nil || *m.Path[0].Speaker != "Alice" || m.Path[1].Speaker != nil {
		t.Fatalf("speaker metadata from the source: %+v", m.Path[:2])
	}
	if m.Path[0].OccurredAt == nil || !m.Path[0].OccurredAt.Equal(t1) || m.Path[3].OccurredAt != nil || m.Path[1].ParentEventID != "a/n1" {
		t.Fatalf("event metadata %+v", m.Path)
	}
	// visible-parts/2: text parts of user/assistant events only; the code part and the tool event are filtered.
	type pk struct {
		e string
		i int
	}
	var got []pk
	for _, p := range m.Parts {
		got = append(got, pk{p.EventID, p.PartIndex})
		if p.Revision != 1 || p.Kind != "text" {
			t.Fatalf("part %+v", p)
		}
	}
	want := []pk{{"a/n1", 0}, {"a/n2", 0}, {"a/n2", 2}, {"a/n4", 0}}
	if len(got) != len(want) {
		t.Fatalf("visible parts %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("visible parts %v, want %v", got, want)
		}
	}
	n4 := longText("n4 base")
	last := m.Parts[3]
	if last.TextBytes != len(n4) || last.TextSHA256 != shaOf([]byte(n4)) || m.Parts[1].TextSHA256 != shaOf([]byte("n2 beta é")) {
		t.Fatalf("part hashes %+v", m.Parts)
	}
	if m.ContextID != app.ConversationContextID("sc") || m.ProjectionVersion != model.VisiblePartsVersion || m.Version != model.ManifestVersion ||
		m.ActiveLeafEventID != "a/n4" || m.Provider != "chatgpt" || m.Origin != "o1" || m.SpaceID != "a" || m.ConversationID != "sc" {
		t.Fatalf("manifest identity %+v", m)
	}
	if m.SourceDigest == "" || m.SourceDigest != m.ComputeSourceDigest() || m.Windows != nil || m.WindowSetDigest != "" {
		t.Fatalf("digests: %+v", m)
	}
	for _, leak := range []string{secretText, "secret reply", "a/x1", "a/x2", "n1 alpha"} {
		if strings.Contains(jsonOf(m), leak) {
			t.Fatalf("manifest carries %q", leak)
		}
	}
	// a repeated read is identical
	m2, _, _ := f.s.ReadManifest(f.ctx, pa, "a", "sc")
	if jsonOf(m) != jsonOf(m2) {
		t.Fatal("ReadManifest is not deterministic")
	}
}

func TestE01OtherPrincipalAndSpaceSeeNothing(t *testing.T) {
	f := newSFX(t)
	// another principal/space: denied, never a manifest
	m, st, err := f.s.ReadManifest(f.ctx, pb, "a", "sc")
	if err != nil || st != model.ReadDenied || m.ConversationID != "" || len(m.Parts) != 0 {
		t.Fatalf("pb on space a: %s %+v %v", st, m, err)
	}
	// a conversation of another space looks exactly like a missing one
	m, st, err = f.s.ReadManifest(f.ctx, pb, "b", "sc")
	_, stMissing, _ := f.s.ReadManifest(f.ctx, pb, "b", "no-such-conversation")
	if err != nil || st != stMissing || st != model.ReadGone || len(m.Parts) != 0 || len(m.Path) != 0 {
		t.Fatalf("pb on b/sc: %s vs %s %v", st, stMissing, err)
	}
	o, err := f.s.ReadObservation(f.ctx, pb, "a", "sc")
	if err == nil && (o.Status == model.ReadOK || len(o.Manifest.Parts) != 0) {
		t.Fatalf("observation leaked to another space: %+v", o)
	}
	if _, err := f.s.ScanProbes(f.ctx, pb, "a", model.ProbeScanLimits{}); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("scan of a foreign space: %v", err)
	}
}

func TestE01DeniedPathEventIsAStatusNotASubset(t *testing.T) {
	f := newSFX(t)
	f.deny("a/n2")
	m, st, err := f.s.ReadManifest(f.ctx, pa, "a", "sc")
	if err != nil || st != model.ReadDenied || len(m.Path) != 0 || len(m.Parts) != 0 || m.SourceDigest != "" {
		t.Fatalf("denied path event: %s %+v %v", st, m, err)
	}
	o := f.observe(pa, "a", "sc")
	if o.Status != model.ReadDenied || o.Seq < 1 || len(o.Manifest.Parts) != 0 || o.Manifest.SourceDigest != "" {
		t.Fatalf("observation of a denied path: %+v", o)
	}
	// a denied status is no permission to dispatch or retire: nothing durable beyond the seq counter
	if f.count("SELECT count(*) FROM extraction_work")+f.count("SELECT count(*) FROM extraction_attempts") != 0 {
		t.Fatal("work or attempts created by a denied read")
	}
}

func TestE01OffPathDenialDoesNotBlock(t *testing.T) {
	f := newSFX(t)
	clean, _, _ := f.s.ReadManifest(f.ctx, pa, "a", "sc")
	f.deny("a/x1", "a/x2")
	m, st, err := f.s.ReadManifest(f.ctx, pa, "a", "sc")
	if err != nil || st != model.ReadOK || m.SourceDigest != clean.SourceDigest {
		t.Fatalf("off-path denial changed the read: %s %v", st, err)
	}
	// and the denied off-path event is not readable through ReadSlice even with correct hashes
	x := model.WindowSlice{EventID: "a/x1", Role: "user", EventRevision: 1, End: len(secretText), PartSHA256: shaOf([]byte(secretText))}
	if b, err := f.s.ReadSlice(f.ctx, pa, x); err == nil || b != nil {
		t.Fatalf("denied off-path slice: %q %v", b, err)
	}
}

func TestE01ReadSliceIsExactAndSafe(t *testing.T) {
	f := newSFX(t)
	m, _, _ := f.s.ReadManifest(f.ctx, pa, "a", "sc")
	long := longText("n4 base")
	whole := sliceFor(m, "a/n4", 0)
	if b, err := f.s.ReadSlice(f.ctx, pa, whole); err != nil || string(b) != long {
		t.Fatalf("whole part: %v", err)
	}
	// a rune-aligned range of the long part
	cut := 100
	for !utf8.RuneStart(long[cut]) {
		cut++
	}
	end := cut + 50
	for end < len(long) && !utf8.RuneStart(long[end]) {
		end++
	}
	sl := whole
	sl.Start, sl.End, sl.Sliced = cut, end, true
	if b, err := f.s.ReadSlice(f.ctx, pa, sl); err != nil || string(b) != long[cut:end] {
		t.Fatalf("range: %q %v", b, err)
	}
	// UTF-8 boundaries
	mid := 0
	for i := 1; i < len(long); i++ {
		if !utf8.RuneStart(long[i]) {
			mid = i
			break
		}
	}
	bad := whole
	bad.Start, bad.End = mid, mid+4
	if b, err := f.s.ReadSlice(f.ctx, pa, bad); !errors.Is(err, model.ErrInvalid) || b != nil {
		t.Fatalf("mid-rune start: %q %v", b, err)
	}
	bad = whole
	bad.End = len(long) + 1
	if b, err := f.s.ReadSlice(f.ctx, pa, bad); !errors.Is(err, model.ErrInvalid) || b != nil {
		t.Fatalf("range beyond the part: %q %v", b, err)
	}
	// substituted slices never give bytes
	for name, mut := range map[string]func(s *model.WindowSlice){
		"hash":     func(s *model.WindowSlice) { s.PartSHA256 = shaOf([]byte("other")) },
		"revision": func(s *model.WindowSlice) { s.EventRevision = 2 },
		"role":     func(s *model.WindowSlice) { s.Role = "assistant" },
	} {
		s := whole
		mut(&s)
		b, err := f.s.ReadSlice(f.ctx, pa, s)
		wantReason(t, err, model.ErrConflict, model.ReasonGuardSourceChanged)
		if b != nil {
			t.Fatalf("%s: bytes returned with an error", name)
		}
	}
	// an event outside the active path is not served even with its exact hash
	x := model.WindowSlice{EventID: "a/x1", Role: "user", EventRevision: 1, End: len(secretText), PartSHA256: shaOf([]byte(secretText))}
	b, err := f.s.ReadSlice(f.ctx, pa, x)
	wantReason(t, err, model.ErrConflict, model.ReasonGuardPathChanged)
	if b != nil {
		t.Fatal("off-path bytes returned")
	}
	// current rights are checked on every call
	f.deny("a/n4")
	if b, err := f.s.ReadSlice(f.ctx, pa, whole); !errors.Is(err, model.ErrDenied) || b != nil {
		t.Fatalf("revoked: %v", err)
	}
	f.allow()
	if b, err := f.s.ReadSlice(f.ctx, pb, whole); !errors.Is(err, model.ErrDenied) || b != nil {
		t.Fatalf("other principal: %v", err)
	}
	// deletion
	f.importConv("a", "chatgpt", "o1", "sc3", "artS3", "a/d1", []model.Event{f.event("sc3", "a/d1", "", "user", "text", 1, &t1, `{}`, "doomed text")})
	m3, _, _ := f.s.ReadManifest(f.ctx, pa, "a", "sc3")
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "artS3"); err != nil {
		t.Fatal(err)
	}
	if b, err := f.s.ReadSlice(f.ctx, pa, sliceFor(m3, "a/d1", 0)); !errors.Is(err, model.ErrDeleted) || b != nil {
		t.Fatalf("deleted: %v", err)
	}
}

func TestE02RepeatScanReadsNoBodiesAndIsUnchanged(t *testing.T) {
	f := newSFX(t)
	scan0 := f.scan(pa, "a")
	if !scan0.Complete || scan0.Reason != "" || len(scan0.Probes) != 2 || scan0.Probes[0].ConversationID != "sc" || scan0.Probes[1].ConversationID != "sc2" {
		t.Fatalf("scan %+v", scan0)
	}
	for _, p := range scan0.Probes {
		if p.Status != model.ReadOK || !model.ValidSHA256Hex(p.ProbeSHA256) || p.Reason != "" {
			t.Fatalf("probe %+v", p)
		}
	}
	d0, err := f.s.DiffProbes(f.ctx, pa, "a", scan0)
	if err != nil || !sameSet(d0.New, "sc", "sc2") || d0.Unchanged != 0 || len(d0.Changed)+len(d0.Missing)+len(d0.Unsettled) != 0 {
		t.Fatalf("first diff %+v %v", d0, err)
	}
	for _, c := range []string{"sc", "sc2"} {
		o := f.observeOK(pa, "a", c)
		p, _ := probeOf(scan0, c)
		if o.Manifest.ProbeSHA256 != p.ProbeSHA256 {
			t.Fatalf("%s: the observation probe differs from the scan probe", c)
		}
	}
	// A metadata scan must not read bodies: corrupt every body of sc2; the scan still works.
	f.exec("UPDATE event_revisions SET body='not json' WHERE event_id LIKE 'a/m%'")
	corpus, control := f.wm()
	seq := f.str("SELECT seq FROM extraction_observe_seq WHERE space_id='a' AND principal='pa'")
	d1 := f.diff(pa, "a")
	if d1.Unchanged != 2 || len(d1.New)+len(d1.Changed)+len(d1.Missing)+len(d1.Unsettled) != 0 {
		t.Fatalf("repeat diff %+v", d1)
	}
	c2, k2 := f.wm()
	if c2 != corpus || k2 != control || f.str("SELECT seq FROM extraction_observe_seq WHERE space_id='a' AND principal='pa'") != seq {
		t.Fatal("a scan moved a watermark or the observation counter")
	}
	if f.count("SELECT count(*) FROM extraction_work")+f.count("SELECT count(*) FROM extraction_tasks")+f.count("SELECT count(*) FROM extraction_attempts") != 0 {
		t.Fatal("a scan created work")
	}
}

func TestE02LeafChangeWithoutWatermark(t *testing.T) {
	f := newSFX(t)
	before := f.observeOK(pa, "a", "sc")
	f.observeOK(pa, "a", "sc2")
	corpus, control := f.wm()
	// the provider selects the other branch: no revision, no new corpus watermark
	f.exec("UPDATE conversations SET active_leaf_event_id='a/x2' WHERE id='sc'")
	if c, k := f.wm(); c != corpus || k != control {
		t.Fatal("fixture error: the watermark moved")
	}
	d := f.diff(pa, "a")
	if !sameSet(d.Changed, "sc") || d.Unchanged != 1 {
		t.Fatalf("diff after a leaf switch: %+v", d)
	}
	after := f.observe(pa, "a", "sc")
	if after.Status != model.ReadOK || after.Manifest.SourceDigest == before.Manifest.SourceDigest || after.Manifest.ProbeSHA256 == before.Manifest.ProbeSHA256 || after.Seq <= before.Seq {
		t.Fatalf("observation after the switch: %+v", after.Manifest)
	}
	var ids []string
	for _, e := range after.Manifest.Path {
		ids = append(ids, e.EventID)
	}
	if strings.Join(ids, ",") != "a/n1,a/x1,a/x2" || strings.Contains(jsonOf(after.Manifest), "n4 base") {
		t.Fatalf("the new visible path %v", ids)
	}
}

func TestE02RevokeAndDeleteWithoutNewRevision(t *testing.T) {
	f := newSFX(t)
	o := f.observeOK(pa, "a", "sc")
	f.observeOK(pa, "a", "sc2")
	// revoke: no new revision anywhere
	f.deny("a/n2")
	sc := f.scan(pa, "a")
	p, _ := probeOf(sc, "sc")
	if p.Status != model.ReadDenied || p.ProbeSHA256 == o.Manifest.ProbeSHA256 {
		t.Fatalf("revoked probe %+v", p)
	}
	d, _ := f.s.DiffProbes(f.ctx, pa, "a", sc)
	if !sameSet(d.Changed, "sc") {
		t.Fatalf("revoke not detected: %+v", d)
	}
	den := f.observe(pa, "a", "sc")
	if den.Status != model.ReadDenied || len(den.Manifest.Parts) != 0 {
		t.Fatalf("revoked read masked as success: %+v", den)
	}
	if err := f.s.MarkSourceStatus(f.ctx, pa, "a", "sc", model.ReadDenied, "", den.Seq); err != nil {
		t.Fatal(err)
	}
	f.allow()
	// the access is back and the bytes are the same: the status is not ok again until it is re-read
	d = f.diff(pa, "a")
	if !sameSet(d.Changed, "sc") {
		t.Fatalf("denied -> ok must be Changed: %+v", d)
	}
	back := f.observeOK(pa, "a", "sc")
	if back.Manifest.SourceDigest != o.Manifest.SourceDigest {
		t.Fatal("the same bytes must give the same digest")
	}
	if d := f.diff(pa, "a"); d.Unchanged != 2 {
		t.Fatalf("after re-observation %+v", d)
	}
	// unavailable -> ok with the very same probe is Changed too
	if err := f.s.MarkSourceStatus(f.ctx, pa, "a", "sc2", model.ReadUnavailable, "", f.observe(pa, "a", "sc2").Seq); err != nil {
		t.Fatal(err)
	}
	if d := f.diff(pa, "a"); !sameSet(d.Changed, "sc2") {
		t.Fatalf("unavailable -> ok: %+v", d)
	}
	f.observeOK(pa, "a", "sc2")
	// deletion without a new revision of anything
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "artS2"); err != nil {
		t.Fatal(err)
	}
	d = f.diff(pa, "a")
	if !sameSet(d.Changed, "sc2") {
		t.Fatalf("deletion not detected: %+v", d)
	}
	del := f.observe(pa, "a", "sc2")
	if del.Status != model.ReadTombstoned || len(del.Manifest.Parts) != 0 {
		t.Fatalf("deleted source: %+v", del)
	}
}

func TestE02BindingChangeMovesProbeAndDigest(t *testing.T) {
	f := newSFX(t)
	before := f.observeOK(pa, "a", "sc")
	f.observeOK(pa, "a", "sc2")
	b1 := model.TimeBinding{Version: model.TimeBindingVersion, Provider: "chatgpt", Origin: "o1", ScopeKind: "corpus", ScopeID: "corpus-1", Zone: "Europe/Moscow"}
	sha1, err := f.s.PutTimeBinding(f.ctx, owner, "a", b1)
	if err != nil || sha1 != b1.SHA256() {
		t.Fatalf("PutTimeBinding %s %v", sha1, err)
	}
	// unknown -> known: events and revisions unchanged
	d := f.diff(pa, "a")
	if !sameSet(d.Changed, "sc", "sc2") {
		t.Fatalf("binding appearance not detected: %+v", d)
	}
	o1 := f.observeOK(pa, "a", "sc")
	f.observeOK(pa, "a", "sc2")
	if o1.Manifest.TimeBindingSHA256 != sha1 || o1.Manifest.SourceDigest == before.Manifest.SourceDigest {
		t.Fatalf("binding in digest: %s", o1.Manifest.TimeBindingSHA256)
	}
	for i, e := range o1.Manifest.Path {
		if e.Revision != before.Manifest.Path[i].Revision {
			t.Fatal("revisions must not change")
		}
		if (e.OccurredAt != nil) != (e.Zone == "Europe/Moscow") {
			t.Fatalf("zone %q on %+v", e.Zone, e)
		}
	}
	// zone change A -> B on the same scope
	b2 := b1
	b2.Zone = "Asia/Tokyo"
	sha2, err := f.s.PutTimeBinding(f.ctx, owner, "a", b2)
	if err != nil || sha2 == sha1 {
		t.Fatal(err)
	}
	if d := f.diff(pa, "a"); !sameSet(d.Changed, "sc", "sc2") {
		t.Fatalf("zone change A->B not detected: %+v", d)
	}
	o2 := f.observeOK(pa, "a", "sc")
	f.observeOK(pa, "a", "sc2")
	if o2.Manifest.TimeBindingSHA256 != sha2 || o2.Manifest.SourceDigest == o1.Manifest.SourceDigest {
		t.Fatal("new zone, same digest")
	}
	// a source-scope binding changes only its conversation
	b3 := model.TimeBinding{Version: model.TimeBindingVersion, Provider: "chatgpt", Origin: "o1", ScopeKind: "source", ScopeID: "sc", Zone: "America/New_York"}
	sha3, err := f.s.PutTimeBinding(f.ctx, owner, "a", b3)
	if err != nil {
		t.Fatal(err)
	}
	if d := f.diff(pa, "a"); !sameSet(d.Changed, "sc") || d.Unchanged != 1 {
		t.Fatalf("source-scope binding must move only its conversation: %+v", d)
	}
	if o3 := f.observe(pa, "a", "sc"); o3.Manifest.TimeBindingSHA256 != sha3 {
		t.Fatal("source scope must win over corpus")
	}
}
