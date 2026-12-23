package rundb_test

import (
	"sync"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
)

// EnsureStandaloneRun: the first claim of a run directory that holds exactly one scope is one
// transaction. Ordinary EnsureRun keeps its semantics.

func TestEnsureStandaloneRunAcceptsEmptyOrItsOwnScopeOnly(t *testing.T) {
	d, err := rundb.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	a, b := spec("scope-a"), spec("scope-b")
	row, err := d.EnsureStandaloneRun(a)
	if err != nil || row.Scope != "scope-a" || row.InstanceID == "" {
		t.Fatalf("empty db: %+v %v", row, err)
	}
	again, err := d.EnsureStandaloneRun(a)
	if err != nil || again.InstanceID != row.InstanceID {
		t.Fatalf("same scope again: %+v %v", again, err)
	}
	if _, err := d.EnsureStandaloneRun(b); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("another scope: %v", err)
	}
	if s, _ := d.Scopes(); len(s) != 1 || s[0] != "scope-a" {
		t.Fatalf("scopes %v after a refused claim", s)
	}
	// same scope, different identity: still drift, as EnsureRun
	changed := a
	changed.CallsCap = 11
	if _, err := d.EnsureStandaloneRun(changed); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("changed spec: %v", err)
	}
	// the ordinary EnsureRun still adds a second scope
	if _, err := d.EnsureRun(b); err != nil {
		t.Fatalf("EnsureRun semantics changed: %v", err)
	}
	if _, err := d.EnsureStandaloneRun(a); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("a db with two scopes is not standalone: %v", err)
	}
}

func TestEnsureStandaloneRunConcurrentClaimsLeaveOneScope(t *testing.T) {
	for i := 0; i < 10; i++ {
		dir := t.TempDir()
		d0, err := rundb.Open(dir) // the empty run.db exists before the claims race
		if err != nil {
			t.Fatal(err)
		}
		d0.Close()
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for k, sc := range []string{"scope-a", "scope-b"} {
			wg.Add(1)
			go func(k int, sc string) {
				defer wg.Done()
				d, err := rundb.Open(dir)
				if err != nil {
					errs[k] = err
					return
				}
				defer d.Close()
				_, errs[k] = d.EnsureStandaloneRun(spec(sc))
			}(k, sc)
		}
		wg.Wait()
		d, _ := rundb.OpenReadOnly(dir)
		s, _ := d.Scopes()
		d.Close()
		won := 0
		for _, e := range errs {
			if e == nil {
				won++
			}
		}
		if won != 1 || len(s) != 1 {
			t.Fatalf("round %d: %d winners, scopes %v, errors %v", i, won, s, errs)
		}
	}
}
