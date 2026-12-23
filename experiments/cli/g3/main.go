// Command minerva-lab g3 runs the G3 cal answer harness, slice 1: index, retrieve, preflight, plan.
package g3

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"

	"github.com/YegorMy/minerva/embed/config"
	"github.com/YegorMy/minerva/experiments/cli/clihelp"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/experiments/g3/suite"
	"github.com/YegorMy/minerva/model"
	rrconfig "github.com/YegorMy/minerva/rerank/config"
)

// RunCLI preserves the standalone command contract for the laboratory entry point.
func RunCLI(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, args, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		stop()
		return 1
	}
	return 0
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || clihelp.Is(args[0]) {
		_, err := io.WriteString(stdout, rootHelp)
		return err
	}
	cmds := map[string]struct {
		help string
		fn   func(context.Context, []string, io.Writer, io.Writer) error
	}{
		"index": {indexHelp, cmdIndex}, "retrieve": {retrieveHelp, cmdRetrieve},
		"preflight": {preflightHelp, cmdPreflight}, "plan": {planHelp, cmdPlan},
		"answer": {answerHelp, cmdAnswer}, "judge": {judgeHelp, cmdJudge}, "o2": {o2Help, cmdO2},
		"calibrate": {calibrateHelp, cmdCalibrate}, "compare": {compareHelp, cmdCompare}, "report": {reportHelp, cmdReport},
		"price-table": {priceTableHelp, cmdPriceTable}, "scope": {scopeHelp, cmdScope}, "source": {"", cmdSource},
	}
	c, ok := cmds[args[0]]
	if !ok {
		return fmt.Errorf("unknown command %q (try --help)", args[0])
	}
	for _, a := range args[1:] {
		if clihelp.Is(a) && c.help != "" {
			_, err := io.WriteString(stdout, c.help)
			return err
		}
	}
	return c.fn(ctx, args[1:], stdout, stderr)
}

type flags struct {
	root, split, freeze, storeDir, space, cell, emb, rr, extraction, out, identity, runDir string
	quiet                                                                                  bool
}

func parse(name string, args []string, want ...string) (flags, error) {
	var f flags
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	strs := map[string]*string{"root": &f.root, "split": &f.split, "freeze-sha": &f.freeze, "store": &f.storeDir, "space": &f.space, "cell": &f.cell,
		"embedding": &f.emb, "reranker": &f.rr, "extraction": &f.extraction, "out": &f.out, "identity": &f.identity, "run": &f.runDir}
	for _, n := range sortedKeys(strs) {
		for _, w := range want {
			if w == n {
				fs.StringVar(strs[n], n, "", "")
			}
		}
	}
	fs.BoolVar(&f.quiet, "quiet", false, "")
	if err := fs.Parse(args); err != nil {
		return f, fmt.Errorf("%s: %v (try --help)", name, err)
	}
	if fs.NArg() > 0 {
		return f, fmt.Errorf("%s: unexpected argument (try --help)", name)
	}
	for _, w := range want {
		if w != "extraction" && *strs[w] == "" {
			return f, fmt.Errorf("%s: --%s is required (try --help)", name, w)
		}
	}
	return f, nil
}

func sortedKeys(m map[string]*string) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func parseCell(s string) (store.CellKey, error) {
	a, e, has := strings.Cut(s, ":")
	k := store.CellKey{Arm: store.Arm(a), Extractor: store.ExtNone}
	if has {
		k.Extractor = store.Extractor(e)
	}
	if !k.Valid() {
		return k, fmt.Errorf("--cell must be raw, memory:terra|luna or hybrid:terra|luna")
	}
	return k, nil
}

func cellName(k store.CellKey) string {
	if k.Arm == store.ArmRaw {
		return "raw"
	}
	return string(k.Arm) + "-" + string(k.Extractor)
}

func progress(f flags, stderr io.Writer, format string, a ...any) {
	if !f.quiet {
		fmt.Fprintf(stderr, format+"\n", a...)
	}
}

func emit(stdout io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s\n", b)
	return err
}

func openSuite(ctx context.Context, f flags) (*suite.Loaded, error) {
	return suite.Open(ctx, f.root, f.split, ident.SHA256(f.freeze))
}

// adapters reads the settings files (loopback only) and returns the live adapters with pins.
func adapters(f flags, p retrieve.RetrievalPolicy) (store.StoreBinding, error) {
	var b store.StoreBinding
	eb, err := artifact.ReadFileLimited(f.emb, config.MaxFileBytes)
	if err != nil {
		return b, errors.New("embedding settings unreadable")
	}
	rb, err := artifact.ReadFileLimited(f.rr, rrconfig.MaxFileBytes)
	if err != nil {
		return b, errors.New("reranker settings unreadable")
	}
	es, err := config.Parse(eb)
	if err != nil {
		return b, err
	}
	rs, err := rrconfig.Parse(rb)
	if err != nil {
		return b, err
	}
	em, err := config.New(es, config.Options{})
	if err != nil {
		return b, err
	}
	rr, err := rrconfig.New(rs, rrconfig.Options{})
	if err != nil {
		return b, err
	}
	b.Embedder, b.Rerank = em, rr
	b.Embedding = store.ProfilePin{ID: em.Profile().ID, SettingsSHA: ident.HashBytes(eb)}
	b.Reranker = store.ProfilePin{ID: rr.Profile().ID, SettingsSHA: ident.HashBytes(rb)}
	b.Search = p.SearchProfile(em.Profile().ID, rr.Profile().ID)
	return b, nil
}

func snapshotSHA(dir string) (ident.SHA256, error) {
	db := filepath.Join(dir, "minerva.db")
	if st, err := os.Lstat(db); err != nil || !st.Mode().IsRegular() {
		return "", errors.New("store has no regular minerva.db")
	}
	if st, err := os.Lstat(db + "-wal"); err == nil && st.Size() > 0 {
		return "", errors.New("store has an unmerged WAL; index a closed snapshot copy")
	}
	f, err := os.Open(db)
	if err != nil {
		return "", errors.New("store unreadable")
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", errors.New("store unreadable")
	}
	return ident.SHA256(hex.EncodeToString(h.Sum(nil))), nil
}

// writeSealed creates path atomically with mode 0444 and never overwrites it.
func writeSealed(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, artifact.DirMode); err != nil {
		return errors.New("cannot create output directory")
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.tmp-%d", filepath.Base(path), os.Getpid()))
	if err := artifact.WriteFileSync(tmp, data); err != nil {
		return errors.New("cannot write output")
	}
	defer os.Remove(tmp)
	if err := os.Chmod(tmp, 0o444); err != nil {
		return errors.New("cannot seal output")
	}
	if err := os.Link(tmp, path); err != nil {
		return ident.Fail(ident.CodeExists, filepath.Base(path))
	}
	return artifact.SyncDir(dir)
}

func notExists(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return ident.Fail(ident.CodeExists, filepath.Base(path))
	}
	return nil
}

type extractionFile struct {
	ConfigID    string `json:"config_id"`
	JobID       string `json:"job_id"`
	ReportSHA   string `json:"report_sha256"`
	Holes       int    `json:"holes"`
	PlanUnknown bool   `json:"plan_unknown"`
}

func cmdIndex(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f, err := parse("index", args, "root", "split", "freeze-sha", "store", "space", "cell", "embedding", "reranker", "extraction", "out")
	if err != nil {
		return err
	}
	k, err := parseCell(f.cell)
	if err != nil {
		return err
	}
	var ext store.ExtractionPin
	if (f.extraction != "") != (k.Arm != store.ArmRaw) {
		return errors.New("--extraction is required for memory and hybrid cells and forbidden for raw")
	}
	if f.extraction != "" {
		xb, err := artifact.ReadFileLimited(f.extraction, 64<<10)
		var x extractionFile
		if err != nil || ident.DecodeJSON(xb, &x) != nil {
			return errors.New("extraction file unreadable")
		}
		ext = store.ExtractionPin{ConfigID: x.ConfigID, JobID: x.JobID, ReportSHA: ident.SHA256(x.ReportSHA), Holes: x.Holes, PlanUnknown: x.PlanUnknown}
	}
	if err := notExists(f.out); err != nil {
		return err
	}
	l, err := openSuite(ctx, f)
	if err != nil {
		return err
	}
	b, err := adapters(f, retrieve.DefaultH1())
	if err != nil {
		return err
	}
	snap, err := snapshotSHA(f.storeDir)
	if err != nil {
		return err
	}
	b.StorePath, b.SpaceID, b.Scope, b.SnapshotSHA, b.Extraction = f.storeDir, f.space, l.SourceScope(), snap, ext
	b.Auth = model.Auth{Principal: "g3-indexer", Owner: true, Writable: true}
	svc, err := store.Open(ctx, b)
	if err != nil {
		return err
	}
	defer svc.Close()
	progress(f, stderr, "index: verifying scope and building %s indexes", cellName(k))
	id, err := store.Build(ctx, svc, b, k)
	if err != nil {
		return err
	}
	data, err := json.Marshal(id)
	if err != nil {
		return err
	}
	if err := writeSealed(f.out, data); err != nil {
		return err
	}
	progress(f, stderr, "index: done")
	return emit(stdout, summaryOf(id))
}

func summaryOf(id store.StoreIndexIdentity) map[string]any {
	m := map[string]any{"cell": cellName(id.Cell), "store_id": id.ID(), "split": id.Split, "logical_source_sha256": id.LogicalSourceSHA, "snapshot_sha256": id.SnapshotSHA,
		"evidence_generation": id.Evidence.ID, "holes": id.Holes, "plan_unknown": id.PlanUnknown}
	if id.Belief != nil {
		m["belief_generation"] = id.Belief.ID
	}
	return m
}

func readIdentity(path string) (store.StoreIndexIdentity, error) {
	var id store.StoreIndexIdentity
	b, err := artifact.ReadFileLimited(path, 1<<20)
	if err != nil || ident.DecodeJSON(b, &id) != nil || !id.Cell.Valid() || !id.LogicalSourceSHA.Valid() || !id.SnapshotSHA.Valid() {
		return id, errors.New("identity file unreadable or malformed")
	}
	return id, nil
}

func cmdRetrieve(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f, err := parse("retrieve", args, "root", "split", "freeze-sha", "store", "space", "cell", "embedding", "reranker", "identity", "run")
	if err != nil {
		return err
	}
	k, err := parseCell(f.cell)
	if err != nil {
		return err
	}
	want, err := readIdentity(f.identity)
	if err != nil {
		return err
	}
	if want.Cell != k || want.Split != f.split {
		return ident.Fail(ident.CodeIdentityDrift, "identity cell or split")
	}
	l, err := openSuite(ctx, f)
	if err != nil {
		return err
	}
	if l.SourceScope().ScopeSHA != want.ScopeSHA {
		return ident.Fail(ident.CodeScopeMismatch, "identity scope")
	}
	p := retrieve.DefaultH1()
	b, err := adapters(f, p)
	if err != nil {
		return err
	}
	b.StorePath, b.SpaceID, b.Scope, b.SnapshotSHA = f.storeDir, f.space, l.SourceScope(), want.SnapshotSHA
	b.Auth = model.Auth{Principal: "g3-indexer", Owner: true}
	b.Extraction = store.ExtractionPin{ConfigID: want.ExtractionConfigID, JobID: want.ExtractionJobID, ReportSHA: want.ExtractionReportSHA, Holes: want.Holes, PlanUnknown: want.PlanUnknown}
	svc, err := store.Open(ctx, b)
	if err != nil {
		return err
	}
	defer svc.Close()
	qs := l.Questions()
	sum := struct {
		Cell      string         `json:"cell"`
		StoreID   ident.SHA256   `json:"store_id"`
		PolicyID  ident.SHA256   `json:"policy_id"`
		Questions int            `json:"questions"`
		Saved     int            `json:"saved"`
		Failed    int            `json:"failed"`
		Failures  map[string]int `json:"failures"`
		Reasons   map[string]int `json:"reasons"`
		Delivered int            `json:"delivered_items"`
	}{cellName(k), want.ID(), p.ID(), len(qs), 0, 0, map[string]int{}, map[string]int{}, 0}
	if err := os.MkdirAll(f.runDir, artifact.DirMode); err != nil {
		return errors.New("cannot create run directory")
	}
	for i, q := range qs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		taskID := cellName(k) + "/" + string(q.ID)
		c, err := retrieve.Retrieve(ctx, svc, p, b, want, k, q)
		if err != nil {
			var re *retrieve.RetrievalError
			if !errors.As(err, &re) {
				return err
			}
			fail := retrieve.RetrievalFailure{TaskID: taskID, Question: q.ID, QuerySHA: ident.HashBytes([]byte(q.Query)), PolicyID: p.ID(), StoreID: want.ID(), Code: re.Code, Route: re.Route}
			if err := retrieve.SaveFailure(f.runDir, fail); err != nil {
				return err
			}
			sum.Failed++
			sum.Failures[string(re.Code)]++
			continue
		}
		pc, err := retrieve.Pack(p, c)
		if err != nil {
			return err
		}
		rec := retrieve.RetrievalRecord{TaskID: taskID, Question: q.ID, QuerySHA: ident.HashBytes([]byte(q.Query)), PolicyID: p.ID(), StoreID: want.ID()}
		if err := retrieve.SaveRecord(f.runDir, pc, rec); err != nil {
			return err
		}
		sum.Saved++
		sum.Delivered += pc.Delivered
		sum.Reasons[string(pc.Reason)]++
		if (i+1)%10 == 0 {
			progress(f, stderr, "retrieve: %d questions done", i+1)
		}
	}
	if err := emit(stdout, sum); err != nil {
		return err
	}
	if sum.Failed > 0 {
		return fmt.Errorf("%d retrieval failures", sum.Failed)
	}
	return nil
}

type planDoc struct {
	Schema   string            `json:"schema"`
	Suite    question.SuitePin `json:"suite"`
	PolicyID ident.SHA256      `json:"policy_id"`
	Cells    []planCell        `json:"cells"`
	Tasks    []planTask        `json:"tasks"`
}

type planCell struct {
	Cell    string       `json:"cell"`
	StoreID ident.SHA256 `json:"store_id"`
}

type planTask struct {
	TaskID   string `json:"task_id"`
	Cell     string `json:"cell"`
	Question string `json:"question"`
}

func buildPlan(ctx context.Context, f flags) (planDoc, error) {
	l, err := openSuite(ctx, f)
	if err != nil {
		return planDoc{}, err
	}
	doc := planDoc{Schema: "g3-retrieval-plan/1", Suite: l.Pin, PolicyID: retrieve.DefaultH1().ID()}
	var ids []store.StoreIndexIdentity
	seen := map[store.CellKey]bool{}
	for _, path := range strings.Split(f.identity, ",") {
		id, err := readIdentity(path)
		if err != nil {
			return doc, err
		}
		if id.Split != l.Pin.Split || id.ScopeSHA != l.Pin.ScopeSHA {
			return doc, ident.Fail(ident.CodeScopeMismatch, "identity")
		}
		if seen[id.Cell] {
			return doc, ident.Fail(ident.CodeDuplicateID, "cell")
		}
		seen[id.Cell] = true
		ids = append(ids, id)
	}
	if err := store.SameCorpus(ids...); err != nil {
		return doc, err
	}
	sort.Slice(ids, func(i, j int) bool { return cellName(ids[i].Cell) < cellName(ids[j].Cell) })
	for _, id := range ids {
		doc.Cells = append(doc.Cells, planCell{cellName(id.Cell), id.ID()})
		for _, q := range l.Questions() {
			doc.Tasks = append(doc.Tasks, planTask{TaskID: cellName(id.Cell) + "/" + string(q.ID), Cell: cellName(id.Cell), Question: string(q.ID)})
		}
	}
	return doc, nil
}

func planSummary(d planDoc) map[string]any {
	return map[string]any{"split": d.Suite.Split, "denominator": d.Suite.Denominator, "suite_sha256": d.Suite.SuiteSHA, "chain_sha256": d.Suite.ChainSHA,
		"scope_sha256": d.Suite.ScopeSHA, "cells": len(d.Cells), "tasks": len(d.Tasks), "policy_id": d.PolicyID, "stores": d.Cells}
}

func cmdPreflight(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f, err := parse("preflight", args, "root", "split", "freeze-sha", "identity")
	if err != nil {
		return err
	}
	d, err := buildPlan(ctx, f)
	if err != nil {
		return err
	}
	return emit(stdout, planSummary(d))
}

func cmdPlan(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f, err := parse("plan", args, "root", "split", "freeze-sha", "identity", "out")
	if err != nil {
		return err
	}
	if err := notExists(f.out); err != nil {
		return err
	}
	d, err := buildPlan(ctx, f)
	if err != nil {
		return err
	}
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if err := writeSealed(f.out, data); err != nil {
		return err
	}
	s := planSummary(d)
	s["plan_sha256"] = ident.HashBytes(data)
	return emit(stdout, s)
}
