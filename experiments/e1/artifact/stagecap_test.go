package artifact

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func TestReserveStageCapIsAtomicAndWrapsCeiling(t *testing.T) {
	l := OpenLedger(filepath.Join(t.TempDir(), "ledger.jsonl"))
	ceil, cap := MustMoney("10"), MustMoney("0.3")
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := l.ReserveStage(res(id, "lane", "0.1"), ceil, cap)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				ok++
			} else if !errors.Is(err, ErrCeiling) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if ok != 3 {
		t.Fatalf("stage cap admitted %d reservations, want 3", ok)
	}
	// another stage is not limited by this stage's cap, the global ceiling still applies
	if err := l.ReserveStage(res("z", "other", "0.1"), ceil, cap); err != nil {
		t.Fatal(err)
	}
	if err := l.ReserveStage(res("y", "other", "20"), ceil, MustMoney("30")); !errors.Is(err, ErrCeiling) {
		t.Fatalf("ceiling not enforced: %v", err)
	}
}
