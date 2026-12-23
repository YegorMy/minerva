package sqlite

// Independent synthetic review probes for fca94a4. Run with Go overlay; no author worktree edits.
import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func TestSolP22ForgedWireWithMatchingWorkStillRefuses(t *testing.T) {
	f := newSFX(t)
	c := f.captureSetup(0)
	req := c.req
	req.Input = bytes.Replace(req.Input, []byte("n1 alpha"), []byte("n1 ALPHA"), 1)
	if bytes.Equal(req.Input, c.req.Input) {
		t.Fatal("fixture")
	}
	reseal(c.cr.M, c.cfg, &req, 0)
	// Unlike the original negative test, provide a real matching WorkKey and guard:
	// the rejection must occur after the entry identity checks.
	we := f.newWork(pa, c.rec, "sc", req.Window)
	req.WorkEpoch, req.Guard.WorkKey, req.Guard.Epoch = we, we.WorkKey, we.Epoch
	if _, err := f.s.CaptureWindow(f.ctx, pa, c.rec.ID, req); !errors.Is(err, model.ErrConflict) || model.ReasonOf(err) != model.ReasonCaptureMismatch {
		t.Fatalf("forged wire with matching work accepted, err=%v", err)
	}
	if f.count("SELECT count(*) FROM extraction_captures WHERE work_key=?", we.WorkKey) != 0 || f.str("SELECT guard_sha FROM extraction_epochs WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch) != "" {
		t.Fatal("refused capture left state")
	}
}

func TestSolP22ConversationRevokeProtectsEveryBodyRead(t *testing.T) {
	f := newSFX(t)
	c := f.captureSetup(0)
	ref := c.mustCapture()
	sl := sliceFor(c.cr.M, "a/n1", 0)
	f.deny("sc")
	_, st, err := f.s.ReadManifest(f.ctx, pa, "a", "sc")
	if err != nil || st != model.ReadDenied {
		t.Fatalf("fixture manifest status=%s err=%v", st, err)
	}
	if b, err := f.s.ReadSlice(f.ctx, pa, sl); !errors.Is(err, model.ErrDenied) || len(b) != 0 {
		t.Errorf("ReadSlice after conversation revoke: bytes=%d err=%v", len(b), err)
	}
	if got, err := f.s.LoadCapture(f.ctx, pa, c.we); !errors.Is(err, model.ErrDenied) || len(got.Input) != 0 {
		t.Errorf("LoadCapture after conversation revoke: bytes=%d err=%v", len(got.Input), err)
	}
	if b, err := f.s.ReadArtifact(f.ctx, pa, ref.InputSHA256, model.EpochRoot(c.we)); !errors.Is(err, model.ErrDenied) || len(b) != 0 {
		t.Errorf("ReadArtifact(window_input) after conversation revoke: bytes=%d err=%v", len(b), err)
	}
}

func TestSolP22StatusDoesNotAcknowledgeAnUnobservedProbe(t *testing.T) {
	f := newSFX(t)
	f.observeOK(pa, "a", "sc")
	f.observeOK(pa, "a", "sc2")
	f.deny("a/n2")
	denied := f.observe(pa, "a", "sc")
	if denied.Status != model.ReadDenied {
		t.Fatal("fixture")
	}
	// During Mark's readSource: metadata probe allows n2, path read denies n2.
	// By Mark's subsequent probeNow the external gate has recovered. SQLite snapshot
	// does not freeze the Gate, so the newer OK signal must not acknowledge the denied observation.
	checks := 0
	f.s.gate = policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation == policy.SourceRead && r.ObjectID == "a/n2" {
			checks++
			if checks == 2 {
				return errors.New("synthetic transient denial")
			}
		}
		return nil
	})
	err := f.s.MarkSourceStatus(f.ctx, pa, "a", "sc", denied.Status, denied.Reason, denied.Seq)
	f.allow()
	if err != nil {
		return
	} // refusing a changed/inconsistent observation is safe
	p, err := f.s.Progress(f.ctx, pa, "a", "sc")
	if err != nil {
		t.Fatal(err)
	}
	d := f.diff(pa, "a")
	if p.SourceStatus == model.ReadDenied && !sameSet(d.Changed, "sc") {
		t.Fatalf("denied status swallowed recovered OK probe: checks=%d progress=%s diff=%+v", checks, p.SourceStatus, d)
	}
}

func TestSolP22UnknownLeafIsNotSuccessfulEmpty(t *testing.T) {
	f := newSFX(t)
	f.importConv("a", "chatgpt", "o1", "sc2", "artUnknownLeaf", "", []model.Event{
		f.event("sc2", "a/m1", "", "user", "text", 1, &t1, `{}`, "m1 text"),
	})
	o := f.observe(pa, "a", "sc2")
	if o.Status == model.ReadOK {
		t.Fatalf("existing conversation with unknown active leaf became OK: parts=%d path=%d digest_present=%v", len(o.Manifest.Parts), len(o.Manifest.Path), o.Manifest.SourceDigest != "")
	}
}

func TestSolP22StatusOKCannotAcknowledgeNewSourceWithoutRecordingIt(t *testing.T) {
	f := newSFX(t)
	old := f.observeOK(pa, "a", "sc")
	f.observeOK(pa, "a", "sc2")
	f.importConv("a", "chatgpt", "o1", "sc", "artUpdatedSource", "a/n4", f.scEvents("updated n4"))
	now := f.observe(pa, "a", "sc")
	if now.Status != model.ReadOK || now.Manifest.SourceDigest == old.Manifest.SourceDigest {
		t.Fatal("fixture")
	}
	if err := f.s.MarkSourceStatus(f.ctx, pa, "a", "sc", model.ReadOK, "", now.Seq); err != nil {
		return
	}
	p, err := f.s.Progress(f.ctx, pa, "a", "sc")
	if err != nil {
		t.Fatal(err)
	}
	d := f.diff(pa, "a")
	if p.ObservedManifest != now.Manifest.SourceDigest && !sameSet(d.Changed, "sc") {
		t.Fatalf("MarkSourceStatus(ok) acknowledged new source without recording it: digest_still_old=%v diff=%+v", p.ObservedManifest == old.Manifest.SourceDigest, d)
	}
}
