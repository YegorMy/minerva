package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
)

// Keep this fixture independent of import/FTS performance: only canonical rows
// used by slice reads are inserted, in one real SQLite transaction.
func sliceChain(tb testing.TB, n int) (*Store, []model.WindowSlice) {
	tb.Helper()
	ctx := context.Background()
	s, err := Open(ctx, tb.TempDir(), nil)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { s.Close() })
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		tb.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO artifacts(id,space_id,digest,size,blob) VALUES('chain-art','a','synthetic',0,'synthetic');
INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id,active_leaf_event_id) VALUES('chain','a','codex','synthetic','chain','','',?)`, fmt.Sprintf("chain/%d", n-1)); err != nil {
		tb.Fatal(err)
	}
	events, err := tx.PrepareContext(ctx, `INSERT INTO events(id,conversation_id,current_revision) VALUES(?,'chain',1)`)
	if err != nil {
		tb.Fatal(err)
	}
	defer events.Close()
	revisions, err := tx.PrepareContext(ctx, `INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw) VALUES(?,1,'chain-art',?,?,'{}','[""]')`)
	if err != nil {
		tb.Fatal(err)
	}
	defer revisions.Close()
	const text = "synthetic chain text é"
	now := time.Now().UTC()
	slices := make([]model.WindowSlice, n)
	parent := ""
	for i := range n {
		id := fmt.Sprintf("chain/%d", i)
		at := now.Add(-time.Duration(n-i) * time.Millisecond)
		body, err := json.Marshal(model.Event{ID: id, ConversationID: "chain", ExternalID: id, ParentID: parent, Role: "user", Kind: "text", OccurredAt: &at, RecordedAt: now, Parts: []model.Part{{Kind: "text", Text: text}}})
		if err != nil {
			tb.Fatal(err)
		}
		if _, err := events.ExecContext(ctx, id); err != nil {
			tb.Fatal(err)
		}
		if _, err := revisions.ExecContext(ctx, id, shaHex(body), string(body)); err != nil {
			tb.Fatal(err)
		}
		slices[i] = model.WindowSlice{EventID: id, EventRevision: 1, Role: "user", End: len(text), PartSHA256: shaHex([]byte(text))}
		parent = id
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return s, slices
}

type sliceQueries struct {
	querier
	parents int
	limit   int
	cancel  context.CancelFunc
}

func (q *sliceQueries) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if strings.Contains(query, "json_extract(r.body,'$.parent_id')") {
		q.parents++
		if q.parents > q.limit {
			q.cancel()
		}
	}
	return q.querier.QueryRowContext(ctx, query, args...)
}

func TestSliceSnapshot100KWalksEachParentOnce(t *testing.T) {
	s, slices := sliceChain(t, 100_000)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := s.snapshot(ctx, func(c querier) error {
		q := &sliceQueries{querier: c, limit: len(slices), cancel: cancel}
		read := s.sliceReader(ctx, q, owner)
		for _, sl := range slices {
			text, err := read(sl)
			if err != nil {
				return err
			}
			if string(text) != "synthetic chain text é" {
				t.Fatal("slice bytes changed")
			}
		}
		if q.parents > len(slices) {
			t.Fatalf("parent queries = %d for %d events", q.parents, len(slices))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSliceSnapshotIsStableAndNextReadRechecksGuards(t *testing.T) {
	s, slices := sliceChain(t, 5)
	ctx := context.Background()
	other, err := sql.Open("sqlite", s.root+"/minerva.db")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := other.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// The path must not change halfway through a batch, even with another writer.
	err = storage.WithSliceReader(ctx, s, owner, func(read storage.SliceReader) error {
		if _, err := read(slices[0]); err != nil {
			return err
		}
		exec("UPDATE conversations SET active_leaf_event_id='chain/1' WHERE id='chain'")
		_, err := read(slices[4])
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.ReadSlice(ctx, owner, slices[4])
	wantReason(t, err, model.ErrConflict, model.ReasonGuardPathChanged)
	exec("UPDATE conversations SET active_leaf_event_id='chain/4' WHERE id='chain'")
	// Same leaf, but a revised ancestor disconnects the old root. No watermark
	// shortcut is allowed to reuse the previous batch's membership.
	exec(`INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw)
SELECT event_id,2,artifact_id,'reparented',json_set(body,'$.parent_id',''),raw,part_raw FROM event_revisions WHERE event_id='chain/3' AND revision=1`)
	exec("UPDATE events SET current_revision=2 WHERE id='chain/3'")
	_, err = s.ReadSlice(ctx, owner, slices[0])
	wantReason(t, err, model.ErrConflict, model.ReasonGuardPathChanged)
	_, err = s.ReadSlice(ctx, owner, slices[3])
	wantReason(t, err, model.ErrConflict, model.ReasonGuardSourceChanged)
	// Membership reuse never caches the policy decision.
	deny := false
	s.gate = policy.GateFunc(func(context.Context, policy.Request) error {
		if deny {
			return model.ErrDenied
		}
		return nil
	})
	err = storage.WithSliceReader(ctx, s, owner, func(read storage.SliceReader) error {
		if _, err := read(slices[4]); err != nil {
			return err
		}
		deny = true
		if b, err := read(slices[4]); !errors.Is(err, model.ErrDenied) || b != nil {
			t.Fatalf("policy revocation: bytes=%d err=%v", len(b), err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s.gate = nil
	exec("UPDATE events SET deleted=1 WHERE id='chain/4'")
	if b, err := s.ReadSlice(ctx, owner, slices[4]); !errors.Is(err, model.ErrDeleted) || b != nil {
		t.Fatalf("deletion: bytes=%d err=%v", len(b), err)
	}
}

func BenchmarkReadSlices100K(b *testing.B) {
	s, slices := sliceChain(b, 100_000)
	ctx := context.Background()
	b.ResetTimer()
	for range b.N {
		err := storage.WithSliceReader(ctx, s, owner, func(read storage.SliceReader) error {
			// Sample the whole chain so the old per-slice walk is measurable.
			for i := range 32 {
				if _, err := read(slices[i*(len(slices)-1)/31]); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}
