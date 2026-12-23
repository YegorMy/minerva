package sqlite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/ownertrace"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

// X and Y share their embedder input. The first slot holds two different vectors;
// both donor-built slots copy X into Y. Only Z changes when the first slot returns.
func TestOwnerVectorSlotParity(t *testing.T) {
	f := newFx(t)
	p, ep := f.proj(), f.emb(false)
	f.imp("a", "xy", map[string][]string{"x": {"same"}, "y": {"same"}})
	x, y := f.doc("a", "x", p.ID, "same", 1, "same"), f.doc("a", "y", p.ID, "same", 1, "same")
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	logs := make(chan string, 12)
	go func() {
		defer close(done)
		f.s.RunEvidenceVectorCache(ctx, "a", func(format string, args ...any) { logs <- fmt.Sprintf(format, args...) })
	}()
	defer func() { cancel(); <-done }()
	await := func(gen, mode string, read int) {
		t.Helper()
		select {
		case line := <-logs:
			if !strings.Contains(line, "stage="+mode+" generation="+gen+" ") || !strings.Contains(line, fmt.Sprintf("vectors_read=%d ", read)) {
				t.Fatal(line)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("cache never ready", gen)
		}
	}
	compare := func(gen string, k int) {
		t.Helper()
		for _, scoped := range []bool{false, true} {
			query := []float32{0, 1, 0}
			search := func() (model.QueryPage, error) {
				if scoped {
					return f.s.QueryScopedVectors(f.ctx, owner, "a", gen, query, k, model.SourceScope{ConversationID: "conv-a"})
				}
				return f.s.QueryVectors(f.ctx, owner, "a", gen, query, k)
			}
			got, err := search()
			if err != nil {
				t.Fatal(err)
			}
			f.s.mu.Lock()
			c := f.s.ownerRAM
			ready := c.ready
			c.ready = nil
			f.s.mu.Unlock()
			want, err := search()
			f.s.mu.Lock()
			c.ready = ready
			f.s.mu.Unlock()
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("scope=%t got %v want %v err=%v", scoped, got, want, err)
			}
		}
	}
	// auto asks for the selection from the matrix and, with it withdrawn, from SQL: both must
	// give want, and the trace must show the first came from the matrix.
	auto := func(gen string, sel *storage.AutoSelection, want ...string) {
		t.Helper()
		var got [2][]string
		for i := range got {
			f.s.mu.Lock()
			c := f.s.ownerRAM
			ready := c.ready
			if i == 1 {
				c.ready = nil
			}
			f.s.mu.Unlock()
			sctx, trace := ownertrace.StartSearch(f.ctx)
			page, err := f.s.QueryAutoVectors(sctx, owner, "a", gen, []float32{0, 1, 0}, 20, sel)
			var buf bytes.Buffer
			trace.SearchDone(log.New(&buf, "", 0), "r", "ok")
			f.s.mu.Lock()
			c.ready = ready
			f.s.mu.Unlock()
			if source := []string{"ram", "sql"}[i]; err != nil || !strings.Contains(buf.String(), "dense_source="+source) {
				t.Fatal(err, buf.String())
			}
			for _, h := range page.Hits {
				got[i] = append(got[i], h.Spans[0].EventID)
			}
			slices.Sort(got[i])
		}
		if !slices.Equal(got[0], want) || !slices.Equal(got[1], want) {
			t.Fatalf("ram %v sql %v want %v", got[0], got[1], want)
		}
	}
	inConv := storage.NewAutoSelection("c", nil, []string{"conv-a"}, []storage.AutoPoint{{EventID: "a/y", Revision: 1}})
	active := ""
	seal := model.Seal{Documents: 2, Vectors: 2, ScanComplete: true, RetainSpare: true, EmbeddingInputPolicy: "test/1"}
	var first string
	for i := range 3 {
		vectors := [][]float32{{1, 0, 0}, {0, 1, 0}}
		if i != 0 {
			donor, err := f.s.ActiveGeneration(f.ctx, owner, "a", model.GenerationVector)
			if err != nil {
				t.Fatal(err)
			}
			found, err := f.s.EvidenceVectorsByInput(f.ctx, owner, donor, []string{x.SourceSHA256})
			if err != nil {
				t.Fatal(err)
			}
			vectors[1] = found[x.SourceSHA256]
		}
		m := f.begin("a", model.GenerationVector, p.ID, ep.ID)
		if err := f.s.PutDocuments(f.ctx, owner, "a", m.ID, []model.IndexDocument{x, y}); err != nil {
			t.Fatal(err)
		}
		if err := f.s.PutVectors(f.ctx, owner, "a", m.ID, []string{x.ID, y.ID}, vectors); err != nil {
			t.Fatal(err)
		}
		if err := f.s.PublishGeneration(f.ctx, owner, "a", m.ID, active, seal); err != nil {
			t.Fatal(err)
		}
		mode := "verify_slot"
		if i == 0 {
			mode = "full"
			first = m.ID
		}
		await(m.ID, mode, 2)
		compare(m.ID, 20)
		auto(m.ID, inConv, "a/x") // full and verify_slot loads both keep the coordinates
		active = m.ID
	}

	f.imp("a", "az", map[string][]string{"z": {"third"}})
	z := f.doc("a", "z", p.ID, "third", 1, "third")
	delta := func() model.GenerationManifest {
		m, _, err := f.s.BeginEvidenceDelta(f.ctx, owner, model.BuildRequest{SpaceID: "a", Kind: model.GenerationVector, ExpectedActive: active}, p.ID, ep.ID, seal.EmbeddingInputPolicy)
		if err != nil || m.ID == "" {
			t.Fatal("delta", err)
		}
		return m
	}
	m := delta()
	if evidenceSlot(m.ID) != first {
		t.Fatal("expected original slot")
	}
	if err := f.s.PutDocuments(f.ctx, owner, "a", m.ID, []model.IndexDocument{z}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PutVectors(f.ctx, owner, "a", m.ID, []string{z.ID, "no-such-key"}, [][]float32{{0, 0, 1}, {0, 0, 1}}); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("expected rollback", err)
	}
	f.s.mu.Lock()
	pending := len(f.s.ownerRAM.pending[first])
	f.s.mu.Unlock()
	if pending != 0 {
		t.Fatal("rolled-back key escaped")
	}
	if err := f.s.PutVectors(f.ctx, owner, "a", m.ID, []string{z.ID}, [][]float32{{0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	seal.Documents, seal.Vectors = 3, 3
	if err := f.s.PublishGeneration(f.ctx, owner, "a", m.ID, "wrong", seal); !errors.Is(err, model.ErrConflict) {
		t.Fatal(err)
	}
	compare(active, 20)
	if err := f.s.PublishGeneration(f.ctx, owner, "a", m.ID, active, seal); err != nil {
		t.Fatal(err)
	}
	await(m.ID, "delta", 2)          // Y and Z; X stays in the same backing vector.
	auto(m.ID, inConv, "a/x", "a/z") // Z arrived in a delta
	auto(m.ID, storage.NewAutoSelection("c", nil, nil, []storage.AutoPoint{{EventID: "a/z", Revision: 1, Allow: true}}), "a/z")
	compare(active, 20)
	compare(m.ID, 20)
	compare(m.ID, 1)
	page, err := f.s.QueryVectors(f.ctx, owner, "a", m.ID, []float32{0, 1, 0}, 1)
	if err != nil || len(page.Hits) != 1 || page.Hits[0].DocID != y.ID {
		t.Fatal("wrong vector after rotation", page, err)
	}
	// Remove Y by journal replay in the next spare. Z needs reinserting there.
	active = m.ID
	if _, err := f.s.db.Exec("UPDATE events SET deleted=1 WHERE id=?", "a/y"); err != nil {
		t.Fatal(err)
	}
	m = delta()
	if err := f.s.PutDocuments(f.ctx, owner, "a", m.ID, []model.IndexDocument{z}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PutVectors(f.ctx, owner, "a", m.ID, []string{z.ID}, [][]float32{{0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	seal.Documents, seal.Vectors = 2, 2
	if err := f.s.PublishGeneration(f.ctx, owner, "a", m.ID, active, seal); err != nil {
		t.Fatal(err)
	}
	await(m.ID, "delta", 1)
	compare(m.ID, 20)
	f.s.mu.Lock()
	before := f.s.ownerRAM.ready
	zVector := &before.rows[before.index[z.ID]].vector[0]
	f.s.mu.Unlock()
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "xy"); err != nil {
		t.Fatal(err)
	}
	await(m.ID, "full", 1)
	f.s.mu.Lock()
	after := f.s.ownerRAM.ready
	reused := after == before && &after.rows[after.index[z.ID]].vector[0] == zVector
	f.s.mu.Unlock()
	if !reused {
		t.Fatal("purge allocated a second matrix for surviving rows")
	}
	compare(m.ID, 20)
}

// A busy WAL reader pool must not hold the primary connection or stall shutdown.
func TestOwnerVectorsWhileWarming(t *testing.T) {
	f := newFx(t)
	f.imp("a", "x", map[string][]string{"x": {"one"}})
	p, ep := f.proj(), f.emb(false)
	d := f.doc("a", "x", p.ID, "one", 1, "one")
	m := f.begin("a", model.GenerationVector, p.ID, ep.ID)
	if err := f.s.PutDocuments(f.ctx, owner, "a", m.ID, []model.IndexDocument{d}); err != nil {
		t.Fatal(err)
	}
	v := []float32{1, 0, 0}
	if err := f.s.PutVectors(f.ctx, owner, "a", m.ID, []string{d.ID}, [][]float32{v}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", m.ID, "", seal(1, 1)); err != nil {
		t.Fatal(err)
	}
	f.s.readerDB.SetMaxOpenConns(1)
	conn, err := f.s.readerDB.Conn(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); f.s.RunEvidenceVectorCache(ctx, "a", t.Logf) }()
	for f.s.readerDB.Stats().WaitCount == 0 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	if ctx.Err() != nil {
		t.Fatal("worker did not reach WAL reader")
	}
	got, err := f.s.QueryVectors(ctx, owner, "a", m.ID, v, 20)
	if err != nil || len(got.Hits) != 1 || got.Hits[0].DocID != d.ID {
		t.Fatal("SQL fallback", got, err)
	}
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	<-done
}

// vectorGen publishes one single-document vector generation over the existing document.
func (f *fx) vectorGen(t *testing.T, active string, d model.IndexDocument, v []float32) model.GenerationManifest {
	t.Helper()
	m := f.begin("a", model.GenerationVector, f.proj().ID, f.emb(false).ID)
	if err := f.s.PutDocuments(f.ctx, owner, "a", m.ID, []model.IndexDocument{d}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PutVectors(f.ctx, owner, "a", m.ID, []string{d.ID}, [][]float32{v}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", m.ID, active, seal(1, 1)); err != nil {
		t.Fatal(err)
	}
	return m
}

// Long candidate scans use their own pool: with every scan connection taken, a short
// read still runs and a dense query waits for the pool, then answers from SQL.
func TestScanPoolBusyKeepsShortReads(t *testing.T) {
	f := newFx(t)
	f.imp("a", "x", map[string][]string{"x": {"one"}})
	d := f.doc("a", "x", f.proj().ID, "one", 1, "one")
	m := f.vectorGen(t, "", d, []float32{1, 0, 0})
	f.s.scanDB.SetMaxOpenConns(1)
	conn, err := f.s.scanDB.Conn(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	ctx, trace := ownertrace.StartSearch(f.ctx)
	result := make(chan error, 1)
	go func() {
		got, err := f.s.QueryVectors(ctx, owner, "a", m.ID, []float32{1, 0, 0}, 5)
		if err == nil && (len(got.Hits) != 1 || got.Hits[0].DocID != d.ID) {
			err = fmt.Errorf("wrong hits %v", got.Hits)
		}
		result <- err
	}()
	for f.s.scanDB.Stats().WaitCount == 0 {
		time.Sleep(time.Millisecond)
	}
	if err := f.s.readerSnapshot(f.ctx, func(q querier) error {
		var n int
		return q.QueryRowContext(f.ctx, "SELECT count(*) FROM generations").Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		t.Fatal("query ran without a scan connection", err)
	default:
	}
	conn.Close()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	trace.SearchDone(log.New(&logs, "", 0), "r", "ok")
	if !strings.Contains(logs.String(), "dense_source=sql") {
		t.Fatal(logs.String())
	}
}

// A search holding the published matrix must not make publish wait on Store.mu, and the
// worker must not edit that matrix until the search is done.
func TestOwnerVectorPublishWhileMatrixHeld(t *testing.T) {
	f := newFx(t)
	f.imp("a", "x", map[string][]string{"x": {"one"}})
	d := f.doc("a", "x", f.proj().ID, "one", 1, "one")
	first := f.vectorGen(t, "", d, []float32{1, 0, 0})
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	logs := make(chan string, 8)
	go func() {
		defer close(done)
		f.s.RunEvidenceVectorCache(ctx, "a", func(format string, args ...any) { logs <- fmt.Sprintf(format, args...) })
	}()
	defer func() { cancel(); <-done }()
	await := func(gen string) {
		t.Helper()
		for {
			select {
			case line := <-logs:
				if strings.Contains(line, "generation="+gen+" ") {
					return
				}
			case <-time.After(10 * time.Second):
				t.Fatal("cache never ready", gen)
			}
		}
	}
	await(first.ID)
	c, held := f.s.holdOwnerMatrix(f.ctx, "a", first.ID, f.emb(false).ID)
	if held == nil {
		t.Fatal("no published matrix")
	}
	second := f.vectorGen(t, first.ID, d, []float32{0, 1, 0}) // returns without waiting for the held matrix
	select {
	case line := <-logs:
		t.Fatal("worker edited a held matrix", line)
	case <-time.After(100 * time.Millisecond):
	}
	if held.gen != first.ID {
		t.Fatal("held matrix changed")
	}
	c.users.Done()
	await(second.ID)
	var buf bytes.Buffer
	tctx, trace := ownertrace.StartSearch(f.ctx)
	got, err := f.s.QueryVectors(tctx, owner, "a", second.ID, []float32{0, 1, 0}, 5)
	if err != nil || len(got.Hits) != 1 || got.Hits[0].DocID != d.ID {
		t.Fatal(got, err)
	}
	trace.SearchDone(log.New(&buf, "", 0), "r", "ok")
	if !strings.Contains(buf.String(), "dense_source=ram") {
		t.Fatal(buf.String())
	}
}
