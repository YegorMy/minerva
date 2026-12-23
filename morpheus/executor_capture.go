package morpheus

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/YegorMy/minerva/extraction/segment"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

// buildWindow reads the source, cuts it with segment.Build and returns the capture request of
// the window named by the work (an exact WindowKey match; no match is a stale refusal).
func (e *Executor) buildWindow(ctx context.Context, jw jobWork, we model.WorkEpoch) (model.WindowCapture, error) {
	cfg := jw.job.Config
	obs, err := e.st.ReadObservation(ctx, e.auth, jw.job.SpaceID, jw.work.ConversationID)
	if err != nil {
		return model.WindowCapture{}, err
	}
	if obs.Status != model.ReadOK {
		if obs.Status == model.ReadDenied {
			return model.WindowCapture{}, fmt.Errorf("morpheus: source read denied: %w", model.ErrDenied)
		}
		return model.WindowCapture{}, &model.StaleError{Reason: model.ReasonGuardSourceChanged}
	}
	m := obs.Manifest
	if m.TimeBindingSHA256 != cfg.TimeBindingSHA256 {
		return model.WindowCapture{}, model.Reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	cut, err := e.cutOnce(ctx, cfg, m)
	if err != nil {
		return model.WindowCapture{}, err
	}
	wins, wires := cut.wins, cut.wires
	idx := -1
	for i, w := range wins {
		if w.Key == jw.work.WindowKey {
			idx = i
		}
	}
	if idx < 0 {
		return model.WindowCapture{}, &model.StaleError{Reason: model.ReasonGuardSourceChanged}
	}
	setDigest := model.ComputeWindowSetDigest(m.SourceDigest, cfg.SegmentationSpec, cfg.SegmentBytes, cfg.WireFormat, wins)
	return model.WindowCapture{WorkEpoch: we, ConfigID: jw.job.ConfigID, Window: wins[idx], WindowSet: wins, Input: wires[idx],
		Guard: model.JobGuard{SpaceID: m.SpaceID, Principal: e.auth.Principal, ConversationID: jw.work.ConversationID, WorkKey: we.WorkKey, Epoch: we.Epoch,
			SourceDigest: m.SourceDigest, WindowSetDigest: setDigest, WindowKey: wins[idx].Key, ProbeSHA256: m.ProbeSHA256, ActiveLeaf: m.ActiveLeafEventID,
			Sources: model.GuardSources(wins[idx])}}, nil
}

// recuts counts segment cuts of a whole conversation (test hook).
var recuts atomic.Int64

const cutKind = "morpheus-cut"

type cutKey struct{ space, conversation string }

// cutIdentity is what a cut depends on. The manifest fields come from a fresh store
// observation of this very call, so a source change in between can never match.
type cutIdentity struct {
	sourceDigest, probe, leaf, binding, spec, wire string
	segmentBytes                                   int
}

type windowCut struct {
	id    cutIdentity
	wins  []model.WindowRef
	wires [][]byte
}

// cutOnce cuts the observed manifest into its window set. Inside a storage.SourceReuse scope
// the cut is shared by every window of the conversation while the freshly observed manifest
// is identical (digest, probe, leaf, binding) to the one it was cut from.
func (e *Executor) cutOnce(ctx context.Context, cfg model.ExtractionConfig, m model.SourceManifest) (*windowCut, error) {
	id := cutIdentity{m.SourceDigest, m.ProbeSHA256, m.ActiveLeafEventID, m.TimeBindingSHA256, cfg.SegmentationSpec, cfg.WireFormat, cfg.SegmentBytes}
	scope := storage.SourceReuseFrom(ctx)
	key := cutKey{m.SpaceID, m.ConversationID}
	if scope != nil {
		if v, ok := scope.Get(cutKind, key); ok && v.(*windowCut).id == id {
			return v.(*windowCut), nil
		}
	}
	events := map[string]model.ManifestEvent{}
	for _, ev := range m.Path {
		events[ev.EventID] = ev
	}
	recuts.Add(1)
	var parts []segment.Part
	err := storage.WithSliceReader(ctx, e.st, e.auth, func(read storage.SliceReader) error {
		for _, p := range m.Parts {
			ev := events[p.EventID]
			text, err := read(model.WindowSlice{EventID: p.EventID, Role: ev.Role, EventRevision: p.Revision, PartIndex: p.PartIndex, End: p.TextBytes, PartSHA256: p.TextSHA256})
			if err != nil {
				return err
			}
			parts = append(parts, segment.Part{EventID: p.EventID, Revision: p.Revision, PartIndex: p.PartIndex, Role: ev.Role, Speaker: ev.Speaker, Time: model.WireEventTime(ev.OccurredAt, ev.SourceTime), Text: text})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	res, err := segment.Build(m.ContextID, parts, cfg.SegmentBytes)
	if err != nil {
		return nil, &model.StaleError{Reason: model.ReasonGuardSourceChanged}
	}
	out := &windowCut{id: id}
	for i, sg := range res.Segments {
		w := model.WindowRef{Ordinal: i + 1, WireSHA256: sha(sg.Wire), WireBytes: len(sg.Wire)}
		for _, ev := range sg.Events {
			mp := m.Parts[ev.PartPos]
			me := events[mp.EventID]
			w.Slices = append(w.Slices, model.WindowSlice{Alias: ev.Alias, EventID: mp.EventID, Role: me.Role, EventRevision: mp.Revision, PartIndex: mp.PartIndex,
				Start: ev.Start, End: ev.End, Sliced: ev.Sliced, PartSHA256: mp.TextSHA256, OccurredAt: me.OccurredAt, SourceTime: me.SourceTime, Zone: me.Zone})
		}
		w.Key = model.ComputeWindowKey(model.WindowKeyInput{SegmentationSpec: cfg.SegmentationSpec, SegmentBytes: cfg.SegmentBytes, WireFormat: cfg.WireFormat,
			ConversationID: m.ConversationID, ContextID: m.ContextID, WireSHA256: w.WireSHA256, Slices: w.KeySlices()})
		out.wins = append(out.wins, w)
		out.wires = append(out.wires, sg.Wire)
	}
	if scope != nil {
		scope.Put(cutKind, key, out)
	}
	return out, nil
}
