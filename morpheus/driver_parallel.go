package morpheus

import (
	"context"
	"sort"
	"sync"

	"github.com/YegorMy/minerva/model"
)

type windowTask struct {
	we           model.WorkEpoch
	conversation string
	ordinal      int
	run          bool
}

type generatedWindow struct {
	outcome model.WindowOutcome
	durable bool
	sum     JobSummary
	err     error
}

func (d *Driver) generate(ctx context.Context, jobID string, task windowTask) generatedWindow {
	r := generatedWindow{sum: JobSummary{Refusals: map[model.ReasonCode]int{}}}
	r.outcome, r.durable, r.err = d.generateWindow(ctx, jobID, task.we, task.run, &r.sum)
	return r
}

func mergeWindowSummary(sum *JobSummary, r JobSummary) {
	sum.Dispatch += r.Dispatch
	sum.Unconfirmed += r.Unconfirmed
	for reason, n := range r.Refusals {
		sum.Refusals[reason] += n
	}
}

// parallel bounds both active generators and buffered outcomes by K. Waves finish
// accounting before ordered apply and budget retries. Workers never share summary
// writes, and every dispatched call is joined before the job session closes.
func (d *Driver) parallel(ctx context.Context, js *JobSession, jobID string, tasks []windowTask, sum *JobSummary) error {
	sort.Slice(tasks, func(i, j int) bool {
		a, b := tasks[i], tasks[j]
		if a.conversation != b.conversation {
			return a.conversation < b.conversation
		}
		if a.ordinal != b.ordinal {
			return a.ordinal < b.ordinal
		}
		return a.we.WorkKey < b.we.WorkKey
	})
	for start := 0; start < len(tasks); start += d.c.Concurrency {
		if stop, err := d.gate(ctx, js, sum); stop {
			return err
		}
		batch := tasks[start:min(start+d.c.Concurrency, len(tasks))]
		results := make([]generatedWindow, len(batch))
		var wg sync.WaitGroup
		for i, task := range batch {
			wg.Add(1)
			go func(i int, task windowTask) { defer wg.Done(); results[i] = d.generate(ctx, jobID, task) }(i, task)
		}
		wg.Wait()
		for _, r := range results {
			mergeWindowSummary(sum, r.sum)
		}
		if stop, err := d.gate(ctx, js, sum); stop {
			return err
		}
		exhausted := false
		for i, task := range batch {
			if stop, err := d.gate(ctx, js, sum); stop {
				return err
			}
			r := results[i]
			// Admission may have failed solely because other calls held reserves. They
			// have now settled. Retry the same work; no attempt existed for that refusal.
			if model.ReasonOf(r.err) == model.ReasonBudgetExhausted && !exhausted {
				retry := d.generate(ctx, jobID, task)
				if r.sum.Dispatch > 0 {
					retry.sum.Dispatch = 0
				} // count windows, not admission probes
				mergeWindowSummary(sum, retry.sum)
				r = retry
			}
			if model.ReasonOf(r.err) == model.ReasonBudgetExhausted {
				exhausted = true
				sum.Refusals[model.ReasonBudgetExhausted]++
				if err := d.note(ctx, task.we, model.ReasonBudgetExhausted); err != nil {
					return err
				}
				continue
			}
			if r.err != nil {
				return d.interrupted(ctx, sum, r.err)
			}
			if _, err := d.applyWindow(ctx, jobID, task.we, r.outcome, r.durable, sum); err != nil {
				return d.interrupted(ctx, sum, err)
			}
		}
		if exhausted {
			return nil
		} // genuine cap: leave the remaining recorded plan unstarted
	}
	return nil
}
