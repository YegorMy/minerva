package sqlite

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
)

// Pause a real manifest read after SQLite pinned its snapshot. Search the
// active index, change the building index, and publish a competitor while paused.
func TestEvidenceDescriptorSnapshotDuringPublication(t *testing.T) {
	f := newFx(t)
	f.imp("a", "input", map[string][]string{"one": {"alpha"}, "two": {"beta"}})
	profile := f.proj()
	alpha := f.doc("a", "one", profile.ID, "alpha", 1, "alpha")
	beta := f.doc("a", "two", profile.ID, "beta", 1, "beta")
	build := func() string {
		t.Helper()
		gen := f.begin("a", model.GenerationLexical, profile.ID, "")
		if err := f.s.PutDocuments(f.ctx, owner, "a", gen.ID, []model.IndexDocument{alpha}); err != nil {
			t.Fatal(err)
		}
		return gen.ID
	}
	active := build()
	if err := f.s.PublishGeneration(f.ctx, owner, "a", active, "", seal(1, 0)); err != nil {
		t.Fatal(err)
	}
	scanned, competing := build(), build()

	entered, resume := make(chan struct{}), make(chan struct{})
	seen := 0
	walk := make(chan error, 1)
	go func() {
		_, err := f.s.WalkEvidenceDescriptors(f.ctx, owner, "a", scanned, func(d model.IndexDocument) error {
			seen++
			if seen == 1 {
				close(entered)
				<-resume
			}
			if d.ID != alpha.ID {
				return fmt.Errorf("unexpected document %s in snapshot", d.ID)
			}
			return nil
		})
		walk <- err
	}()
	select {
	case <-entered:
	case err := <-walk:
		t.Fatalf("reader never saw the first descriptor: %v", err)
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("reader never entered snapshot")
	}

	// Bound the regression even for a main mutex that outlives cancellation.
	ctx, cancel := context.WithTimeout(f.ctx, 3*time.Second)
	defer cancel()
	work := make(chan error, 1)
	go func() {
		page, err := f.s.QueryLexical(ctx, owner, "a", active, "alpha", 1)
		if err == nil && len(page.Hits) != 1 {
			err = fmt.Errorf("active FTS returned %d hits", len(page.Hits))
		}
		if err == nil {
			err = f.s.PutDocuments(ctx, owner, "a", scanned, []model.IndexDocument{beta})
		}
		if err == nil {
			err = f.s.PublishGeneration(ctx, owner, "a", competing, active, seal(1, 0))
		}
		work <- err
	}()
	var workErr error
	select {
	case workErr = <-work:
		close(resume)
	case <-ctx.Done():
		close(resume)
		<-work
		workErr = ctx.Err()
	}
	walkErr := <-walk
	if workErr != nil || walkErr != nil || seen != 1 {
		t.Fatalf("concurrent work %v, walk %v, visited %d", workErr, walkErr, seen)
	}

	if err := f.s.PublishGeneration(f.ctx, owner, "a", scanned, active, seal(2, 0)); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("stale publish: %v", err)
	}
	head, err := f.s.ActiveGeneration(f.ctx, owner, "a", model.GenerationLexical)
	if err != nil || head.ID != competing {
		t.Fatalf("active after conflict: %s, %v", head.ID, err)
	}
}
