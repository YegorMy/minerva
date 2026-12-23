package sqlite

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// Delta probes; inject with a Go overlay without editing the author's worktree.
func TestSolDeltaR3SameJobAcceptedNeedsRelease(t *testing.T) {
	for _, takeover := range []bool{false, true} {
		t.Run(fmt.Sprintf("takeover=%v", takeover), func(t *testing.T) {
			j := newJFX(t)
			r := j.job(j.s, pa, "L-delta-r3", metBudget(1000, 4))
			we := j.work(j.s, pa, r, 1)
			c := j.mustClaim(j.s, pa, r, we, "first", 10)
			body := []byte(`{"items":[]}`)
			if out, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("first", body, 2), body, c.Token); err != nil || !out.Accepted {
				t.Fatalf("setup accept: %+v %v", out, err)
			}
			h := j.handle()
			if takeover {
				j.expire(r.ID)
				if _, err := h.AcquireProcessingLease(j.ctx, pa, r.ID, "replacement", time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := j.claim(h, pa, r, we, "second", 10); !errors.Is(err, model.ErrConflict) {
				t.Errorf("new dispatch without ReleaseAccepted: %v", err)
			}
			if n := j.count("SELECT count(*) FROM extraction_attempts"); n != 1 {
				t.Errorf("provider attempts=%d, want 1", n)
			}
			if lt := totals(t, j, j.s, pa, r.LedgerID); lt.OpenReservedPico != 0 {
				t.Errorf("new paid reserve over a usable accepted result: %+v", lt)
			}
		})
	}
}

func TestSolDeltaR4DenialDuringArtifactPut(t *testing.T) {
	// E1 is checked in depsLive, then in each of the two putArtifactTx calls.
	for _, denyAt := range []int{2, 3} {
		t.Run(fmt.Sprintf("source_check_%d", denyAt), func(t *testing.T) {
			j := newJFX(t)
			checks := 0
			j.s.Close()
			j.open(policy.GateFunc(func(_ context.Context, req policy.Request) error {
				if req.Operation == policy.SourceRead && req.ObjectID == "a/e1" {
					checks++
					if checks >= denyAt {
						return errors.New("revoked")
					}
				}
				return nil
			}))
			r := j.job(j.s, pa, "L-delta-r4", metBudget(1000, 4))
			we := j.work(j.s, pa, r, 1)
			c := j.mustClaim(j.s, pa, r, we, "first", 10)
			body := []byte(`{"quote":"E1 recognisable text alpha"}`)
			out, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("first", body, 2), body, c.Token)
			if err != nil || out.Accepted || out.Disposition != model.ReasonGuardSourceDenied {
				t.Errorf("denied accept must settle without publication: %+v %v", out, err)
			}
			if lt := totals(t, j, j.s, pa, r.LedgerID); lt.MeteredPicoUSD != 2 || lt.OpenReservedPico != 0 {
				t.Errorf("lost cost after source check %d: %+v", checks, lt)
			}
			if n := j.count("SELECT count(*) FROM extraction_artifacts WHERE body IS NOT NULL"); n != 0 {
				t.Errorf("denied accept left %d bodies", n)
			}
			if n := j.count("SELECT count(*) FROM extraction_artifact_roots"); n != 0 {
				t.Errorf("denied accept left %d roots", n)
			}
		})
	}
}
