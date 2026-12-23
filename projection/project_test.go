package projection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

// ---- peer group 1/2: scope, path and split isolation, verbatim copy -------------------------

func TestScopeFileFormat(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, tc := range map[string]struct{ content, code string }{
		"empty":     {"", "scope_empty"},
		"duplicate": {"conv-A\nconv-B\nconv-A\n", "scope_duplicate"},
		"crlf":      {"conv-A\r\nconv-B\r\n", "scope_format"},
		"blank":     {"conv-A\n\nconv-B\n", "scope_format"},
		"space":     {"conv A\n", "scope_format"},
		"badutf8":   {"conv-\xff\n", "scope_format"},
	} {
		_, err := ReadScope(write(name, tc.content))
		mustCode(t, err, tc.code)
	}
	// unsorted input is canonicalised: the hash is of sorted IDs, one per line, trailing LF.
	s, err := ReadScope(write("ok", "conv-B\nconv-A\n"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(s.IDs, ",") != "conv-A,conv-B" || s.SHA256 != ScopeSHA([]string{"conv-A", "conv-B"}) {
		t.Fatalf("scope %+v", s)
	}
	if s.SHA256 != sha256Hex([]byte("conv-A\nconv-B\n")) {
		t.Fatalf("scope hash is not sha256 of canonical bytes")
	}
}

func TestProjectCopiesOnlyOnPathChainVerbatim(t *testing.T) {
	f := newFixture(t)
	m, out := f.projectDev(t, "dev-store")
	src, dst := rawDB(t, f.snap), storeDB(t, out)

	// only conv-A, only the on-path chain of all roles; off-path e3, foreign conv-B/C absent.
	if got := rows(t, dst, "SELECT id FROM conversations"); strings.Join(got, ",") != "conv-A" {
		t.Fatalf("conversations %v", got)
	}
	want := "A/e1,A/e2,A/e4,A/e5,A/e6,A/e7"
	if got := rows(t, dst, "SELECT id FROM events"); strings.Join(got, ",") != want {
		t.Fatalf("events %v, want %s", got, want)
	}
	for _, q := range []string{"SELECT body FROM event_revisions", "SELECT text FROM event_fts", "SELECT raw FROM event_revisions"} {
		for _, r := range rows(t, dst, q) {
			if strings.Contains(r, offMarker) || strings.Contains(r, foreignTxt) || strings.Contains(r, "beta") {
				t.Fatalf("off-path or foreign text present via %s", q)
			}
		}
	}
	// only the current revision, with its ORIGINAL number (e4 is revision 2; revision 1 absent).
	if got := rows(t, dst, "SELECT event_id,revision FROM event_revisions"); len(got) != 6 {
		t.Fatalf("revisions %v", got)
	}
	if got := rows(t, dst, "SELECT current_revision FROM events WHERE id='A/e4'"); got[0] != "2" {
		t.Fatalf("e4 revision %v", got)
	}
	// byte-exact stored columns against the snapshot's current revisions.
	cols := `SELECT e.id,e.conversation_id,e.current_revision,r.artifact_id,r.digest,r.body,r.raw,r.part_raw
 FROM events e JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision WHERE e.conversation_id='conv-A' AND e.id<>'A/e3'`
	a, b := rows(t, src, cols), rows(t, dst, cols)
	if len(a) != 6 || strings.Join(a, "\x00") != strings.Join(b, "\x00") {
		t.Fatalf("event rows differ from snapshot:\n%q\n%q", a, b)
	}
	occ := `SELECT o.event_id,o.revision,o.artifact_id,o.locator,o.ordinal FROM occurrences o JOIN events e ON e.id=o.event_id AND e.current_revision=o.revision WHERE e.conversation_id='conv-A' AND e.id<>'A/e3'`
	oa, ob := rows(t, src, occ), rows(t, dst, occ)
	if len(oa) != 7 || strings.Join(oa, "\x00") != strings.Join(ob, "\x00") {
		t.Fatalf("occurrences differ (want 7 incl. two for e2):\n%q\n%q", oa, ob)
	}
	conv := "SELECT id,space_id,provider,origin,external_id,title,parent_id,active_leaf_event_id FROM conversations WHERE id='conv-A'"
	if x, y := rows(t, src, conv), rows(t, dst, conv); strings.Join(x, "") != strings.Join(y, "") {
		t.Fatalf("conversation row %q vs %q", x, y)
	}
	// time and text are inside body; spot-check the exact serialized fragments survive.
	body := rows(t, dst, "SELECT body FROM event_revisions WHERE event_id='A/e2'")[0]
	for _, frag := range []string{`Привет \u003cмир\u003e \u0026 co`, `"occurred_at":"2026-03-02T10:00:00.123+03:00"`} {
		if !strings.Contains(body, frag) {
			t.Fatalf("body lost %q: %s", frag, body)
		}
	}
	if raw := rows(t, dst, "SELECT raw FROM event_revisions WHERE event_id='A/e2'")[0]; raw != `b:{ "metadata" : {"x":1} }` {
		t.Fatalf("raw bytes changed: %q", raw)
	}
	if pr := rows(t, dst, "SELECT part_raw FROM event_revisions WHERE event_id='A/e2'")[0]; !strings.Contains(pr, `{ \"k\" : [1, 2] }`) {
		t.Fatalf("part_raw changed: %q", pr)
	}
	if m.Counts.Conversations != 1 || m.Counts.Events != 6 || m.Counts.OffPathSkipped != 1 || m.Counts.Occurrences != 7 || m.Counts.Artifacts != 2 {
		t.Fatalf("counts %+v", m.Counts)
	}
	if m.Counts.VisibleParts != len(visibleA) || m.Counts.VisibleBytes != visibleBytes(visibleA) {
		t.Fatalf("visible %d/%d, want %d/%d (split.py definition)", m.Counts.VisibleParts, m.Counts.VisibleBytes, len(visibleA), visibleBytes(visibleA))
	}
}

func TestPlaceholdersKeepOriginalArtifactIDsAndNoBlobIsRead(t *testing.T) {
	f := newFixture(t)
	_, out := f.projectDev(t, "dev-store")
	dst, src := storeDB(t, out), rawDB(t, f.snap)
	q := "SELECT id,space_id,digest,size,deleted FROM artifacts"
	got := rows(t, dst, q+" WHERE id IN ('art-1','art-2')")
	want := rows(t, src, q+" WHERE id IN ('art-1','art-2')")
	if len(got) != 2 || strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("placeholders %q want %q", got, want)
	}
	if all := rows(t, dst, "SELECT id FROM artifacts"); strings.Join(all, ",") != "art-1,art-2" {
		t.Fatalf("only artifacts of copied revisions may exist (art-off is off-path): %v", all)
	}
	if blobs := rows(t, dst, "SELECT blob FROM artifacts WHERE blob<>''"); len(blobs) != 0 {
		t.Fatalf("placeholders carry blob references: %v", blobs)
	}
	if fk := rows(t, dst, "PRAGMA foreign_key_check"); len(fk) != 0 {
		t.Fatalf("foreign key violations: %v", fk)
	}
	// the snapshot's blob column (a marker) was never read into any projection output.
	db, _ := os.ReadFile(filepath.Join(out, "minerva.db"))
	mf, _ := os.ReadFile(out + ".manifest.json")
	if bytes.Contains(db, []byte(blobMarker)) || bytes.Contains(mf, []byte(blobMarker)) {
		t.Fatal("blob column content leaked into the projection")
	}
	if _, err := os.Stat(filepath.Join(out, "blobs")); err == nil {
		t.Fatal("projection created a blob directory")
	}
}

func TestProjectedStoreWorksWithStagePublicReads(t *testing.T) {
	f := newFixture(t)
	m, out := f.projectDev(t, "dev-store")
	ctx := context.Background()
	s, err := sqlite.Open(ctx, out, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	auth := model.Auth{Principal: "p", Spaces: []string{fxSpace}, Writable: true}
	scan, err := s.ScanProbes(ctx, auth, fxSpace, model.ProbeScanLimits{})
	if err != nil || !scan.Complete || len(scan.Probes) != 1 || scan.Probes[0].ConversationID != "conv-A" {
		t.Fatalf("scan %+v err %v (want exactly the scoped conversation, complete)", scan, err)
	}
	man, st, err := s.ReadManifest(ctx, auth, fxSpace, "conv-A")
	if err != nil || st != model.ReadOK {
		t.Fatalf("ReadManifest %s %v", st, err)
	}
	var ids []string
	for _, e := range man.Path {
		ids = append(ids, e.EventID)
		if e.EventID == "A/e4" && e.Revision != 2 {
			t.Fatalf("e4 revision %d", e.Revision)
		}
	}
	if strings.Join(ids, ",") != "A/e1,A/e2,A/e4,A/e5,A/e7,A/e6" {
		t.Fatalf("active path %v", ids)
	}
	if man.TimeBindingSHA256 != m.TimeBindingSHA256 || man.TimeBindingSHA256 != BindingFor(fxProvider, fxOrigin, "Europe/Moscow").SHA256() {
		t.Fatalf("binding %s vs manifest %s", man.TimeBindingSHA256, m.TimeBindingSHA256)
	}
	// visible-parts/2 (engine) is wider than the split manifest's visible_bytes definition: it also
	// keeps the hidden event and the whitespace-only part (6 parts, not 4). The projection copies
	// everything; it must not narrow either.
	if len(man.Parts) != 6 {
		t.Fatalf("visible parts %d, want 6", len(man.Parts))
	}
	for _, p := range man.Parts {
		if p.EventID == "A/e4" && (p.Revision != 2 || p.TextBytes != len("answer v2 — ünï")) {
			t.Fatalf("part %+v", p)
		}
	}
}

// ---- peer group 3: determinism, manifest, namespace -----------------------------------------

func TestDeterministicAcrossRunsAndExecutionCopies(t *testing.T) {
	f := newFixture(t)
	m1, out1 := f.projectDev(t, "run1")
	m2, out2 := f.projectDev(t, "run2")
	b1, err := m1.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := m2.CanonicalJSON()
	if !bytes.Equal(b1, b2) || m1.StoreManifestSHA256 == "" || m1.StoreManifestSHA256 != m2.StoreManifestSHA256 {
		t.Fatalf("two runs differ:\n%s\n%s", b1, b2)
	}
	f1, _ := os.ReadFile(out1 + ".manifest.json")
	f2, _ := os.ReadFile(out2 + ".manifest.json")
	if !bytes.Equal(f1, b1) || !bytes.Equal(f2, b1) {
		t.Fatal("written manifest is not the canonical JSON")
	}
	// baseline vs execution copy: equal logical hash, Verify green on both.
	exec := f.out("exec-terra")
	copyDir(t, out1, exec)
	h0, err := StoreManifestSHA(context.Background(), out1)
	if err != nil {
		t.Fatal(err)
	}
	h1, err := StoreManifestSHA(context.Background(), exec)
	if err != nil || h0 != h1 || h0 != m1.StoreManifestSHA256 {
		t.Fatalf("baseline %s copy %s manifest %s err %v", h0, h1, m1.StoreManifestSHA256, err)
	}
	for _, dir := range []string{out1, exec} {
		rep, err := Verify(context.Background(), VerifyRequest{StoreDir: dir, ManifestPath: out1 + ".manifest.json"})
		if err != nil || rep.Status != "ok" || rep.StoreManifestSHA256 != h0 {
			t.Fatalf("verify %s: %+v %v", dir, rep, err)
		}
	}
	// the manifest contains no conversation text and no blob or off-path material.
	for _, marker := range []string{"Привет", "answer v2", "beta", offMarker, foreignTxt, blobMarker, "Alpha"} {
		if bytes.Contains(b1, []byte(marker)) {
			t.Fatalf("manifest contains text %q", marker)
		}
	}
	// no creation timestamp, no per-profile ConfigID in the projection manifest.
	var generic map[string]any
	_ = json.Unmarshal(b1, &generic)
	for _, k := range []string{"config_id", "created_at", "recorded_at"} {
		if _, ok := generic[k]; ok {
			t.Fatalf("manifest has field %s", k)
		}
	}
}

func TestNamespaceBindingAndZone(t *testing.T) {
	f := newFixture(t)
	m, _ := f.projectDev(t, "dev-store")
	bind := BindingFor(fxProvider, fxOrigin, "Europe/Moscow")
	if bind.Zone != "Europe/Moscow" || bind.ScopeKind != "corpus" || bind.Validate() != nil {
		t.Fatalf("binding %+v", bind)
	}
	ns := Namespace("dev", f.snapSHA, m.ScopeSHA256, bind.SHA256())
	want := "g3/dev/" + f.snapSHA[:12] + "/" + m.ScopeSHA256[:12] + "/" + bind.SHA256()[:12]
	if ns != want || m.SourceNamespace != want || m.TimeBindingSHA256 != bind.SHA256() {
		t.Fatalf("namespace %q manifest %q want %q", ns, m.SourceNamespace, want)
	}
	// vector 9: another zone is another binding hash and another namespace.
	other := BindingFor(fxProvider, fxOrigin, "UTC")
	if other.SHA256() == bind.SHA256() || Namespace("dev", f.snapSHA, m.ScopeSHA256, other.SHA256()) == ns {
		t.Fatal("zone does not influence binding/namespace")
	}
	req := f.request("dev", f.dev, f.out("zone-utc"))
	req.Zone = "UTC"
	mu, err := Project(context.Background(), req)
	if err != nil || mu.TimeBindingSHA256 == m.TimeBindingSHA256 || mu.SourceNamespace == m.SourceNamespace || mu.StoreManifestSHA256 == m.StoreManifestSHA256 {
		t.Fatalf("utc projection %+v %v", mu, err)
	}
	// a stated namespace must equal the computed one.
	req = f.request("dev", f.dev, f.out("ns-ok"))
	req.Namespace = ns
	if _, err := Project(context.Background(), req); err != nil {
		t.Fatalf("matching namespace refused: %v", err)
	}
	req = f.request("dev", f.dev, f.out("ns-bad"))
	req.Namespace = ns[:len(ns)-1] + "0"
	_, err = Project(context.Background(), req)
	mustCode(t, err, "namespace_mismatch")
	if exists(req.OutDir) || exists(req.ManifestOut) {
		t.Fatal("namespace_mismatch left output behind")
	}
	// different splits are physically separate stores with disjoint content.
	req = f.request("cal", f.cal, f.out("cal-store"))
	mc, err := Project(context.Background(), req)
	if err != nil || mc.SourceNamespace == m.SourceNamespace || mc.StoreManifestSHA256 == m.StoreManifestSHA256 {
		t.Fatalf("cal %+v %v", mc, err)
	}
	if got := rows(t, storeDB(t, req.OutDir), "SELECT id FROM conversations"); strings.Join(got, ",") != "conv-B" {
		t.Fatalf("cal store holds %v", got)
	}
}

func TestStoreManifestSHACoversEveryLogicalRowKind(t *testing.T) {
	f := newFixture(t)
	m, out := f.projectDev(t, "baseline")
	mutations := map[string]string{
		"source text":    "UPDATE event_revisions SET body=body||' ' WHERE event_id='A/e2'",
		"raw":            "UPDATE event_revisions SET raw=x'7b7d' WHERE event_id='A/e2'",
		"part_raw":       "UPDATE event_revisions SET part_raw='[\"\",\"\"]' WHERE event_id='A/e2'",
		"revision":       "UPDATE event_revisions SET revision=3 WHERE event_id='A/e4'; UPDATE events SET current_revision=3 WHERE id='A/e4'",
		"occurrence":     "UPDATE occurrences SET locator='x' WHERE event_id='A/e2' AND artifact_id='art-2'",
		"occurrence ord": "UPDATE occurrences SET ordinal=99 WHERE event_id='A/e2' AND artifact_id='art-2'",
		"placeholder":    "UPDATE artifacts SET digest='zz' WHERE id='art-1'",
		"binding":        "UPDATE extraction_time_binding SET binding_sha256='0'||substr(binding_sha256,2)",
		"conversation":   "UPDATE conversations SET title='changed'",
		"leaf":           "UPDATE conversations SET active_leaf_event_id='A/e4'",
	}
	for name, stmt := range mutations {
		cp := f.out("mut-" + strings.ReplaceAll(name, " ", "-"))
		copyDir(t, out, cp)
		db := mustOpenRW(t, filepath.Join(cp, "minerva.db"))
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		db.Close()
		os.Remove(filepath.Join(cp, "minerva.db-wal"))
		os.Remove(filepath.Join(cp, "minerva.db-shm"))
		h, err := StoreManifestSHA(context.Background(), cp)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if h == m.StoreManifestSHA256 {
			t.Fatalf("hash blind to %s", name)
		}
		_, err = Verify(context.Background(), VerifyRequest{StoreDir: cp, ManifestPath: out + ".manifest.json"})
		if err == nil {
			t.Fatalf("verify accepted tampered store (%s)", name)
		}
	}
	// service-only rows do not enter the hash: import_runs, audit and context timestamps.
	cp := f.out("svc")
	copyDir(t, out, cp)
	db := mustOpenRW(t, filepath.Join(cp, "minerva.db"))
	_, err := db.Exec("UPDATE contexts SET created_at='1999-01-01T00:00:00Z'; INSERT INTO audit_events(principal,operation,target_id,recorded_at) VALUES('x','y','z','t')")
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(cp, "minerva.db-wal"))
	os.Remove(filepath.Join(cp, "minerva.db-shm"))
	if h, err := StoreManifestSHA(context.Background(), cp); err != nil || h != m.StoreManifestSHA256 {
		t.Fatalf("service rows changed the logical hash: %s %v", h, err)
	}
}

// ---- peer group 4: refusals, read-only snapshot, cleanup ------------------------------------

func TestProjectRefusals(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	scope := func(name string, ids ...string) string {
		p := f.out(name)
		writeScope(t, p, ids...)
		return p
	}
	cases := []struct {
		name string
		code string
		mod  func(r *Request)
	}{
		{"missing id", "scope_unknown_id", func(r *Request) { r.ScopeFile = scope("miss.ids", "conv-A", "conv-ghost") }},
		{"wrong snapshot sha", "snapshot_sha_mismatch", func(r *Request) { r.ExpectSnapshotSHA = strings.Repeat("0", 64) }},
		{"bad sha format", "snapshot_sha_mismatch", func(r *Request) { r.ExpectSnapshotSHA = "abc" }},
		{"bad split", "split_invalid", func(r *Request) { r.Split = "train" }},
		{"bad zone", "zone_invalid", func(r *Request) { r.Zone = "Mars/Base" }},
		{"empty zone", "zone_invalid", func(r *Request) { r.Zone = "" }},
		{"local zone", "zone_invalid", func(r *Request) { r.Zone = "Local" }},
		{"duplicate scope", "scope_duplicate", func(r *Request) { r.ScopeFile = scope("dup.ids", "conv-A", "conv-A") }},
		{"empty scope", "scope_empty", func(r *Request) { r.ScopeFile = scope("none.ids") }},
		{"mixed origin", "scope_mixed_origin", func(r *Request) { r.ScopeFile = scope("mix.ids", "conv-A", "conv-D") }},
		{"dangling parent", "path_incomplete", func(r *Request) { r.ScopeFile = scope("dangling.ids", "conv-E") }},
		{"no leaf", "path_incomplete", func(r *Request) { r.ScopeFile = scope("noleaf.ids", "conv-F") }},
		{"cycle", "path_incomplete", func(r *Request) { r.ScopeFile = scope("cycle.ids", "conv-G") }},
		{"missing snapshot", "snapshot_unreadable", func(r *Request) { r.SnapshotPath = f.out("nope.db") }},
		{"relative-less out", "out_invalid", func(r *Request) { r.OutDir = "" }},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := f.request("dev", f.dev, f.out("refused-"+string(rune('a'+i))))
			c.mod(&r)
			_, err := Project(ctx, r)
			mustCode(t, err, c.code)
			if r.OutDir != "" && exists(r.OutDir) || exists(f.out("refused-"+string(rune('a'+i))+".manifest.json")) {
				t.Fatal("refusal left an output behind")
			}
		})
	}
}

func TestExistingOutputIsRefusedAndNeverTouched(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, name := range []string{"empty", "nonempty"} {
		out := f.out("pre-" + name)
		if err := os.Mkdir(out, 0700); err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(out, "keep")
		if name == "nonempty" {
			os.WriteFile(sentinel, []byte("precious"), 0600)
		}
		before := listDir(t, out)
		_, err := Project(ctx, f.request("dev", f.dev, out))
		mustCode(t, err, "out_exists")
		if got := listDir(t, out); strings.Join(got, ",") != strings.Join(before, ",") {
			t.Fatalf("%s out was modified: %v -> %v", name, before, got)
		}
	}
	r := f.request("dev", f.dev, f.out("fresh"))
	if err := os.WriteFile(r.ManifestOut, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := Project(ctx, r)
	mustCode(t, err, "out_exists")
	if b, _ := os.ReadFile(r.ManifestOut); string(b) != "keep" || exists(r.OutDir) {
		t.Fatal("existing manifest-out was overwritten or a store was created")
	}
	// a symlink is not an acceptable out either.
	link := f.out("link")
	if err := os.Symlink(f.dir, link); err != nil {
		t.Fatal(err)
	}
	_, err = Project(ctx, f.request("dev", f.dev, link))
	mustCode(t, err, "out_exists")
}

func TestFailureRemovesOnlyWhatThisCallCreated(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	defer func() { projectFault = nil }()
	for _, stage := range []string{"after_claim", "after_import", "before_manifest"} {
		projectFault = func(s string) error {
			if s == stage {
				return errors.New("injected")
			}
			return nil
		}
		r := f.request("dev", f.dev, f.out("fault-"+stage))
		_, err := Project(ctx, r)
		if err == nil || !strings.Contains(err.Error(), "injected") {
			t.Fatalf("stage %s: %v", stage, err)
		}
		if exists(r.OutDir) || exists(r.ManifestOut) {
			t.Fatalf("stage %s left output behind", stage)
		}
	}
	// the destination appears between the pre-check and creation: refused, and the stranger's
	// directory (and its content) is left alone.
	var stranger string
	projectFault = func(s string) error {
		if s == "before_claim" {
			os.Mkdir(stranger, 0700)
			os.WriteFile(filepath.Join(stranger, "theirs"), []byte("x"), 0600)
		}
		return nil
	}
	r := f.request("dev", f.dev, f.out("race"))
	stranger = r.OutDir
	_, err := Project(ctx, r)
	mustCode(t, err, "out_exists")
	if b, e := os.ReadFile(filepath.Join(stranger, "theirs")); e != nil || string(b) != "x" {
		t.Fatal("cleanup removed a directory this call did not create")
	}
	if exists(r.ManifestOut) {
		t.Fatal("manifest-out left behind")
	}
	// same for the manifest file.
	projectFault = func(s string) error {
		if s == "before_claim" {
			os.WriteFile(r2manifest(f), []byte("theirs"), 0600)
		}
		return nil
	}
	r = f.request("dev", f.dev, f.out("race2"))
	_, err = Project(ctx, r)
	mustCode(t, err, "out_exists")
	if b, _ := os.ReadFile(r.ManifestOut); string(b) != "theirs" || exists(r.OutDir) {
		t.Fatal("racing manifest-out was removed or store left behind")
	}
}

func r2manifest(f *fixture) string { return f.out("race2.manifest.json") }

func TestSnapshotIsReadOnlyAndUntouched(t *testing.T) {
	f := newFixture(t)
	before := listDir(t, filepath.Dir(f.snap))
	f.projectDev(t, "dev-store")
	f.projectDev(t, "dev-store-2")
	if sha256File(t, f.snap) != f.snapSHA {
		t.Fatal("snapshot bytes changed")
	}
	after := listDir(t, filepath.Dir(f.snap))
	if strings.Join(before, ",") != strings.Join(after, ",") {
		t.Fatalf("snapshot directory changed (size/mtime/mode/new files):\n%v\n%v", before, after)
	}
	for _, s := range []string{"-wal", "-shm", "-journal"} {
		if exists(f.snap + s) {
			t.Fatalf("snapshot got a %s file", s)
		}
	}
	if exists(filepath.Join(filepath.Dir(f.snap), ".lock")) {
		t.Fatal("snapshot got a .lock")
	}
	// a read-only directory proves nothing is written next to it either.
	if err := os.Chmod(filepath.Dir(f.snap), 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Dir(f.snap), 0700)
	if _, err := Project(context.Background(), f.request("dev", f.dev, f.out("ro-dir"))); err != nil {
		t.Fatalf("projection from a read-only snapshot directory: %v", err)
	}
}

func TestOpenSnapshotChecksShaFirstAndRefusesWal(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := OpenSnapshot(ctx, f.snap, strings.Repeat("a", 64)); Code(err) != "snapshot_sha_mismatch" {
		t.Fatalf("got %v", err)
	}
	r, err := OpenSnapshot(ctx, f.snap, f.snapSHA)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Recheck(); err != nil {
		t.Fatalf("recheck: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("second Close must be harmless: %v", err)
	}
	// a leftover WAL would be ignored by an immutable open: refuse instead of reading stale data.
	cp := f.out("walcopy.db")
	b, _ := os.ReadFile(f.snap)
	os.WriteFile(cp, b, 0600)
	os.WriteFile(cp+"-wal", []byte("x"), 0600)
	_, err = OpenSnapshot(ctx, cp, f.snapSHA)
	mustCode(t, err, "snapshot_has_wal")
	// the snapshot changing between open and recheck is detected.
	cp2 := f.out("mutating.db")
	os.WriteFile(cp2, b, 0600)
	r, err = OpenSnapshot(ctx, cp2, f.snapSHA)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	os.WriteFile(cp2, append(b, 0), 0600)
	mustCode(t, r.Recheck(), "snapshot_changed")
}

func TestWalkPath(t *testing.T) {
	rows := map[string]PathRow{
		"a": {Event: model.Event{ID: "a", ConversationID: "c"}},
		"b": {Event: model.Event{ID: "b", ConversationID: "c", ParentID: "a"}},
		"c": {Event: model.Event{ID: "c", ConversationID: "c", ParentID: "b"}},
		"x": {Event: model.Event{ID: "x", ConversationID: "other", ParentID: "a"}},
		"y": {Event: model.Event{ID: "y", ConversationID: "c", ParentID: "z"}},
		"p": {Event: model.Event{ID: "p", ConversationID: "c", ParentID: "q"}},
		"q": {Event: model.Event{ID: "q", ConversationID: "c", ParentID: "p"}},
	}
	load := func(id string) (PathRow, bool, error) { r, ok := rows[id]; return r, ok, nil }
	path, err := WalkPath("c", "c", load)
	if err != nil || len(path) != 3 || path[0].Event.ID != "a" || path[2].Event.ID != "c" {
		t.Fatalf("path %v %v", path, err)
	}
	for _, leaf := range []string{"", "x", "y", "p", "ghost"} {
		if _, err := WalkPath(leaf, "c", load); Code(err) != "path_incomplete" {
			t.Fatalf("leaf %q: %v", leaf, err)
		}
	}
}

// ---- writer contract ---------------------------------------------------------------------------

func miniProjection(t *testing.T) storage.Projection {
	t.Helper()
	ev := model.Event{ID: "w/e1", ConversationID: "w", ExternalID: "x", Role: "user", Kind: "text", Revision: 0, Parts: []model.Part{{Kind: "text", Text: "hi"}}}
	body, _ := json.Marshal(ev)
	return storage.Projection{
		SpaceID:       fxSpace,
		Conversations: []model.Conversation{{ID: "w", SpaceID: fxSpace, Provider: fxProvider, Origin: fxOrigin, ExternalID: "ext", Title: "t", ActiveLeafEventID: "w/e1"}},
		Artifacts:     []storage.ProjectionArtifact{{ID: "wa", SpaceID: fxSpace, Digest: "d", Size: 3}},
		Events: []storage.ProjectionEvent{{ID: "w/e1", ConversationID: "w", ArtifactID: "wa", Revision: 7, Digest: "dg",
			Body: body, Raw: []byte("{}"), PartRaw: []byte(`[""]`), Occurrences: []storage.ProjectionOccurrence{{ArtifactID: "wa", Locator: "l", Ordinal: 1}}}},
		Binding: BindingFor(fxProvider, fxOrigin, "Europe/Moscow"),
	}
}

func TestImportProjectionIsVerbatimOnceAndAtomicallyEmptyChecked(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "s")
	s, err := sqlite.Open(ctx, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := miniProjection(t)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = s.ImportProjection(ctx, fxOwner, p) }()
	}
	wg.Wait()
	ok := 0
	for _, e := range errs {
		switch {
		case e == nil:
			ok++
		case !errors.Is(e, storage.ErrProjectionNotEmpty):
			t.Fatalf("unexpected error %v", e)
		}
	}
	if ok != 1 {
		t.Fatalf("%d concurrent imports succeeded, want exactly 1 (%v)", ok, errs)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db := storeDB(t, root)
	if got := rows(t, db, "SELECT event_id,revision,artifact_id,digest FROM event_revisions"); strings.Join(got, "") != "w/e1|7|wa|dg" {
		t.Fatalf("revision row %v", got)
	}
	if got := rows(t, db, "SELECT current_revision FROM events"); got[0] != "7" {
		t.Fatalf("current_revision %v", got)
	}
	// a store that holds anything (here: an unrelated conversation) is refused before writes.
	s, err = sqlite.Open(ctx, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.ImportProjection(ctx, fxOwner, miniProjection(t)); !errors.Is(err, storage.ErrProjectionNotEmpty) {
		t.Fatalf("non-empty store accepted: %v", err)
	}
}

func TestImportProjectionRejectsInconsistentInputWithoutWrites(t *testing.T) {
	ctx := context.Background()
	for name, mod := range map[string]func(p *storage.Projection){
		"occurrence of an artifact without placeholder": func(p *storage.Projection) { p.Events[0].Occurrences[0].ArtifactID = "zz" },
		"event of an unknown conversation":              func(p *storage.Projection) { p.Events[0].ConversationID = "nope" },
		"body of another event":                         func(p *storage.Projection) { p.Events[0].ID = "other" },
		"revision zero":                                 func(p *storage.Projection) { p.Events[0].Revision = 0 },
		"no occurrence":                                 func(p *storage.Projection) { p.Events[0].Occurrences = nil },
		"invalid binding":                               func(p *storage.Projection) { p.Binding.Zone = "" },
		"foreign space conversation":                    func(p *storage.Projection) { p.Conversations[0].SpaceID = "zz" },
	} {
		root := filepath.Join(t.TempDir(), "s")
		s, err := sqlite.Open(ctx, root, nil)
		if err != nil {
			t.Fatal(err)
		}
		p := miniProjection(t)
		mod(&p)
		if err := s.ImportProjection(ctx, fxOwner, p); err == nil {
			t.Fatalf("%s accepted", name)
		}
		// nothing was written: the valid projection still imports into the same store.
		if err := s.ImportProjection(ctx, fxOwner, miniProjection(t)); err != nil {
			t.Fatalf("%s: store not clean after refusal: %v", name, err)
		}
		s.Close()
	}
	// a non-owner is refused.
	s, _ := sqlite.Open(ctx, filepath.Join(t.TempDir(), "s"), nil)
	defer s.Close()
	if err := s.ImportProjection(ctx, model.Auth{Principal: "x", Spaces: []string{fxSpace}, Writable: true}, miniProjection(t)); err == nil {
		t.Fatal("non-owner may write a projection")
	}
}

func TestVerifyChecksScopeAndSnapshotWhenGiven(t *testing.T) {
	f := newFixture(t)
	m, out := f.projectDev(t, "dev-store")
	mp := out + ".manifest.json"
	ctx := context.Background()
	rep, err := Verify(ctx, VerifyRequest{StoreDir: out, ManifestPath: mp, SnapshotPath: f.snap, ExpectSnapshotSHA: f.snapSHA, ScopeFile: f.dev})
	if err != nil || rep.Status != "ok" || rep.Conversations != 1 || rep.Events != m.Counts.Events {
		t.Fatalf("%+v %v", rep, err)
	}
	_, err = Verify(ctx, VerifyRequest{StoreDir: out, ManifestPath: mp, ScopeFile: f.cal})
	mustCode(t, err, "scope_mismatch")
	_, err = Verify(ctx, VerifyRequest{StoreDir: out, ManifestPath: mp, SnapshotPath: f.snap, ExpectSnapshotSHA: strings.Repeat("1", 64)})
	mustCode(t, err, "snapshot_sha_mismatch")
	// the manifest of another store does not verify this one.
	_, calOut := func() (Manifest, string) {
		mc, e := Project(ctx, f.request("cal", f.cal, f.out("cal-store")))
		if e != nil {
			t.Fatal(e)
		}
		return mc, f.out("cal-store")
	}()
	_, err = Verify(ctx, VerifyRequest{StoreDir: calOut, ManifestPath: mp})
	mustCode(t, err, "store_manifest_mismatch")
	// a manifest with a tampered namespace is refused even when the store is intact.
	var gm Manifest
	b, _ := os.ReadFile(mp)
	json.Unmarshal(b, &gm)
	gm.SourceNamespace = "g3/dev/x"
	nb, _ := gm.CanonicalJSON()
	bad := f.out("bad.manifest.json")
	os.WriteFile(bad, nb, 0600)
	_, err = Verify(ctx, VerifyRequest{StoreDir: out, ManifestPath: bad})
	mustCode(t, err, "manifest_invalid")
}
