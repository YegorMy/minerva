package judge_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/judge"
)

func TestSolCSyntheticConcurrentVersionAdmission(t *testing.T) {
	// All completions come from in-process fake backends, with normal live contexts.
	ctx := context.Background()
	for trial := 0; trial < 12; trial++ {
		p := haikuProfile()
		table, f, dir := priceTable(t, p), anthropicFunding(t), t.TempDir()
		if _, err := judge.RunSyntheticMetered(ctx, dir, synthBackend(t, nil), apiOpts(t, haikuSettings, f, 20*usd, table)); err != nil {
			t.Fatal(err)
		}
		const n = 12
		options := make([]judge.RunOptions, n)
		backends := make([]apiJudge, n)
		for i := 0; i < n; i++ {
			options[i] = apiOpts(t, haikuSettings+strings.Repeat(" ", i+1), f, 20*usd, table)
			backends[i] = synthBackend(t, nil)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				_, _ = judge.RunSyntheticMetered(ctx, dir, backends[i], options[i])
			}(i)
		}
		close(start)
		wg.Wait()
		d, err := rundb.OpenReadOnly(dir)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := d.Tasks(judge.SyntheticScope)
		d.Close()
		if err != nil {
			t.Fatal(err)
		}
		versions := 0
		for _, r := range rows {
			if r.Kind == "judge-version" {
				versions++
			}
		}
		if versions > judge.MaxVersions {
			known := map[string]bool{}
			for _, r := range rows {
				known[r.TaskID] = true
			}
			executed, calls := 0, 0
			for i := 0; i <= n && executed < 3; i++ {
				s := haikuSettings + strings.Repeat(" ", i)
				if !known["judge-version/"+string(judge.DefaultIdentity([]byte(s)).ID())] {
					continue
				}
				b := synthBackend(t, nil)
				_, err := judge.RunSyntheticMetered(context.Background(), dir, b, apiOpts(t, s, f, 20*usd, table))
				if err != nil {
					t.Fatalf("%d versions registered; replay %d: %v", versions, i, err)
				}
				executed++
				calls += b.callCount()
			}
			st, err := judge.SyntheticStatus(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Fatalf("trial %d: %d versions registered (maximum %d); replay accepted %d distinct versions, %d new fake calls, %d total calls", trial, versions, judge.MaxVersions, executed, calls, st.Calls)
		}
	}
}
