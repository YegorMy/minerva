package armdb_test

import (
	"context"
	"testing"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armdb"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armtest"
	"github.com/YegorMy/minerva/runner"
)

// cancelBackend cancels the context after the call was sent.
type cancelBackend struct {
	*fakeBackend
	cancel context.CancelFunc
}

func (b cancelBackend) Generate(c context.Context, r runner.Request) runner.Completion {
	out := b.fakeBackend.Generate(c, r)
	b.cancel()
	return out
}

// A cancel after dispatch never loses the paid cost: a priced call settles at its cost, an
// unpriced one is unknown and keeps its reserve; a restart ends the task without a second call.
func TestCancelAfterDispatchKeepsMoney(t *testing.T) {
	cases := []struct {
		name   string
		script []runner.Completion
		want   arm.TerminalOutcome
	}{
		{"priced", baseScript(), arm.OutcomeFailed},
		{"unpriced", []runner.Completion{{Status: runner.StatusOK, Content: []byte(`{}`)}}, arm.OutcomeUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, opts{script: c.script})
			e.open()
			cctx, cancel := context.WithCancel(ctx)
			defer cancel()
			br, err := armdb.NewBridge(armdb.Config{DB: e.db, Scope: e.scope, Backend: cancelBackend{e.backend, cancel},
				Timeout: time.Second, ProfileID: "profile-1", Price: e.price, Limits: testLimits, ReserveBound: e.rsv.bound})
			if err != nil {
				t.Fatal(err)
			}
			a := schemaArm{&armtest.ScriptedAgent{ArmSpec: e.spec}}
			out, err := e.exec(br, specDigest(e.spec), "profile-1").Run(cctx, a, e.task, e.input())
			if err != nil || out.Code != c.want {
				t.Fatalf("code=%s err=%v, want %s", out.Code, err, c.want)
			}
			ex, _ := e.db.Exposure(e.scope)
			if c.want == arm.OutcomeFailed {
				if cost, _ := e.price.Cost(e.backend.Profile(), usage()); ex.SettledPico != cost || cost == 0 {
					t.Errorf("settled %d, want %d", ex.SettledPico, cost)
				}
			} else if ex.UnknownReservePico == 0 || ex.UnknownReservePico != e.unknownReserve() {
				t.Errorf("reserve not held: %+v", ex)
			}
			if again, err := e.run(e.open()); err != nil || again.Code != c.want || e.backend.Calls() != 1 {
				t.Errorf("restart: code=%s err=%v calls=%d", again.Code, err, e.backend.Calls())
			}
			e.oneEffectPerAttempt()
		})
	}
}
