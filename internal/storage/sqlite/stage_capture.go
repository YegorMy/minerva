package sqlite

// RFC-014 P2.2a capture: the exact input of one extraction call and its guard are verified against
// the authorized source and stored BEFORE dispatch, in one transaction that is never held while a
// model runs. The store re-renders the wire bytes of the whole window set from source slices with
// the pure model.RenderWire and requires byte equality, so a caller cannot smuggle text, roles or
// aliases that the source does not have, whatever hashes it presents. Corrections are snapshotted
// once at capture; a replay returns the stored guard and a correction that arrives later is only
// reported by RecheckCapture (the commit-time check is P2.3).

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/storage"
)

var _ storage.CaptureStore = (*Store)(nil)

func capMismatch() error { return reasoned(model.ErrConflict, model.ReasonCaptureMismatch) }

// guardSourcesOf derives the guard sources of a window: one entry per event in order, the part hashes
// indexed by part index ("" for parts of the event that are outside the window).
func guardSourcesOf(w model.WindowRef) []model.GuardSource {
	var out []model.GuardSource
	for _, sl := range w.Slices {
		if n := len(out); n == 0 || out[n-1].EventID != sl.EventID {
			out = append(out, model.GuardSource{EventID: sl.EventID, Revision: sl.EventRevision})
		}
		g := &out[len(out)-1]
		for len(g.PartSHA256) <= sl.PartIndex {
			g.PartSHA256 = append(g.PartSHA256, "")
		}
		g.PartSHA256[sl.PartIndex] = sl.PartSHA256
	}
	return out
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// renderWindow verifies every slice of w against the authorized source and renders its wire bytes.
func renderWindow(rs srcRead, byID map[string]pathEvent, w model.WindowRef) ([]byte, error) {
	if len(w.Slices) == 0 {
		return nil, capMismatch()
	}
	zones := rs.zones()
	seen := map[string]bool{}
	events := make([]model.WireEvent, 0, len(w.Slices))
	for _, sl := range w.Slices {
		pe, ok := byID[sl.EventID]
		if !ok || sl.EventRevision != pe.Revision || sl.Role != pe.Event.Role || !pe.visiblePart(sl.PartIndex) {
			return nil, capMismatch()
		}
		text := pe.Event.Parts[sl.PartIndex].Text
		if shaHex([]byte(text)) != sl.PartSHA256 || sl.Start < 0 || sl.End <= sl.Start || sl.End > len(text) || !runeBoundary(text, sl.Start) || !runeBoundary(text, sl.End) {
			return nil, capMismatch()
		}
		sliced := sl.Start != 0 || sl.End != len(text)
		alias := model.WireAlias(sl.EventID, sl.EventRevision, sl.PartIndex, sliced, sl.Start, sl.End)
		if sl.Sliced != sliced || sl.Alias != alias || seen[alias] {
			return nil, capMismatch()
		}
		seen[alias] = true
		me := zones[sl.EventID]
		if (sl.OccurredAt == nil) != (pe.Event.OccurredAt == nil) || sl.OccurredAt != nil && !sl.OccurredAt.Equal(*pe.Event.OccurredAt) || sl.Zone != me.Zone || !sameSourceTime(sl.SourceTime, pe.Event.SourceTime) {
			return nil, capMismatch()
		}
		events = append(events, model.WireEvent{EventID: alias, Role: pe.Event.Role, Speaker: pe.speaker(), Time: model.WireEventTime(pe.Event.OccurredAt, pe.Event.SourceTime), Text: text[sl.Start:sl.End]})
	}
	return model.RenderWire(model.WireConversation{ConversationID: rs.Manifest.ContextID, ContextID: rs.Manifest.ContextID, Events: events})
}

func sameSourceTime(a, b *model.SourceTime) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// verifiedSet is the outcome of checking one whole window set against one read: coverage,
// every window's wire/key, and the set digest. It depends on nothing else of a capture.
type verifiedSet struct {
	digest string
	idx    map[model.WindowKey]int // -1 marks a key that occurs twice
}

func verifySet(rs srcRead, cfg model.ExtractionConfig, set []model.WindowRef) (*verifiedSet, error) {
	m := rs.Manifest
	byID := rs.byID()
	vs := &verifiedSet{idx: map[model.WindowKey]int{}}
	parts, covered := 0, 0 // coverage: the slices of all windows, in order, cover every visible part exactly once
	for wi, w := range set {
		wire, err := renderWindow(rs, byID, w)
		if err != nil {
			return nil, err
		}
		key := model.ComputeWindowKey(model.WindowKeyInput{SegmentationSpec: cfg.SegmentationSpec, SegmentBytes: cfg.SegmentBytes, WireFormat: cfg.WireFormat,
			ConversationID: m.ConversationID, ContextID: m.ContextID, WireSHA256: shaHex(wire), Slices: w.KeySlices()})
		if w.WireSHA256 != shaHex(wire) || w.WireBytes != len(wire) || len(wire) > cfg.SegmentBytes || w.Key != key {
			return nil, capMismatch()
		}
		if _, dup := vs.idx[w.Key]; dup {
			vs.idx[w.Key] = -1
		} else {
			vs.idx[w.Key] = wi
		}
		for _, sl := range w.Slices {
			if parts >= len(m.Parts) {
				return nil, capMismatch()
			}
			p := m.Parts[parts]
			if sl.EventID != p.EventID || sl.EventRevision != p.Revision || sl.PartIndex != p.PartIndex || sl.Start != covered || sl.PartSHA256 != p.TextSHA256 {
				return nil, capMismatch()
			}
			covered = sl.End
			if covered == p.TextBytes {
				parts++
				covered = 0
			}
		}
	}
	if parts != len(m.Parts) || covered != 0 {
		return nil, capMismatch()
	}
	vs.digest = model.ComputeWindowSetDigest(m.SourceDigest, cfg.SegmentationSpec, cfg.SegmentBytes, cfg.WireFormat, set)
	return vs, nil
}

// verifyCapture re-derives the window, the whole window set and their digests from the source.
// The set-level part is memoised on the read: while a reused read stays valid (same stamp) the
// same set is verified once. The chosen window is always re-rendered and compared byte for byte.
func verifyCapture(rs srcRead, cfg model.ExtractionConfig, cp model.WindowCapture, setJSON []byte) error {
	if len(cp.WindowSet) == 0 {
		return capMismatch()
	}
	memo := shaHex(setJSON) + "|" + cfg.SegmentationSpec + "|" + strconv.Itoa(cfg.SegmentBytes) + "|" + cfg.WireFormat
	vs := rs.index().sets[memo]
	if vs == nil {
		var err error
		if vs, err = verifySet(rs, cfg, cp.WindowSet); err != nil {
			return err
		}
		if rs.ix != nil {
			rs.ix.sets = map[string]*verifiedSet{memo: vs} // one set per read is enough
		}
	}
	idx, ok := vs.idx[cp.Window.Key]
	if !ok || idx < 0 {
		return capMismatch()
	}
	wire, err := renderWindow(rs, rs.byID(), cp.WindowSet[idx])
	if err != nil || !bytes.Equal(wire, cp.Input) || !sameJSON(cp.WindowSet[idx], cp.Window) {
		return capMismatch()
	}
	if vs.digest != cp.Guard.WindowSetDigest || !sameJSON(cp.Guard.Sources, guardSourcesOf(cp.Window)) {
		return capMismatch()
	}
	return nil
}

// guardVsSource maps a stored/offered guard against the current read to a guard_* reason ("" = current).
func guardVsSource(rs srcRead, g model.JobGuard) model.ReasonCode {
	switch rs.Status {
	case model.ReadOK:
	case model.ReadDenied:
		return model.ReasonGuardSourceDenied
	default:
		return model.ReasonGuardSourceChanged
	}
	m := rs.Manifest
	if g.ActiveLeaf != m.ActiveLeafEventID {
		return model.ReasonGuardPathChanged
	}
	if g.SourceDigest != m.SourceDigest {
		return model.ReasonGuardSourceChanged
	}
	return ""
}

func (s *Store) CaptureWindow(ctx context.Context, auth model.Auth, jobID string, cp model.WindowCapture) (model.CaptureRef, error) {
	if err := cp.WorkEpoch.Validate(); err != nil {
		return model.CaptureRef{}, err
	}
	if len(cp.Input) == 0 || cp.Guard.WorkKey != cp.WorkKey || cp.Guard.Epoch != cp.Epoch {
		return model.CaptureRef{}, model.ErrInvalid
	}
	var ref model.CaptureRef
	err := s.txn(ctx, "capture", func(c querier) error {
		job, err := s.authJob(ctx, c, auth, jobID, true)
		if err != nil {
			return err
		}
		if cp.Guard.SpaceID != job.Space || cp.Guard.Principal != job.Principal {
			return model.ErrDenied
		}
		work, err := loadWork(ctx, c, cp.WorkKey)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				return model.ErrDenied
			}
			return err
		}
		member, err := taskExists(ctx, c, job.ID, work.Key)
		if err != nil {
			return err
		}
		if work.Principal != job.Principal || work.Space != job.Space || !member {
			return model.ErrDenied
		}
		if work.ConfigID != job.ConfigID || cp.ConfigID != job.ConfigID {
			return reasoned(model.ErrConflict, model.ReasonConfigMismatch)
		}
		var cfgJSON string
		if err := c.QueryRowContext(ctx, "SELECT config_json FROM extraction_jobs WHERE id=?", job.ID).Scan(&cfgJSON); err != nil {
			return err
		}
		var cfg model.ExtractionConfig
		if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
			return err
		}
		if string(cp.Window.Key) != work.WindowKey || cp.Guard.ConversationID != work.Conversation || cp.Guard.WindowKey != cp.Window.Key {
			return capMismatch()
		}
		if cp.Epoch != work.CurrentEpoch {
			return stale(model.ReasonSupersededEpoch)
		}
		rs, err := s.readSourceTx(ctx, c, auth, job.Space, work.Conversation)
		if err != nil {
			return err
		}
		if rs.Status == model.ReadUnavailable {
			return reasoned(model.ErrConflict, rs.Reason) // an incomplete read is neither a change nor a denial
		}
		if r := guardVsSource(rs, cp.Guard); r != "" {
			return stale(r)
		}
		m := rs.Manifest
		if cfg.TimeBindingSHA256 != m.TimeBindingSHA256 || cfg.WireFormat != model.WireFormatVersion || cfg.VisibleParts != m.ProjectionVersion {
			return reasoned(model.ErrConflict, model.ReasonConfigMismatch)
		}
		if cp.Guard.ProbeSHA256 != m.ProbeSHA256 {
			return stale(model.ReasonGuardSourceChanged)
		}
		setJSON, _ := json.Marshal(cp.WindowSet)
		if err := verifyCapture(rs, cfg, cp, setJSON); err != nil {
			return err
		}
		setSHA := shaHex(setJSON)
		inputSHA := shaHex(cp.Input)
		windowJSON, _ := json.Marshal(cp.Window)
		// replay of an identical capture returns the stored guard and does not re-snapshot corrections
		var ex struct{ job, cfg, key, wire, window, setSHA, gsha, gjson string }
		err = c.QueryRowContext(ctx, "SELECT job_id,config_id,window_key,wire_sha256,window_json,window_set_sha256,guard_sha,guard_json FROM extraction_captures WHERE work_key=? AND epoch=?", cp.WorkKey, cp.Epoch).
			Scan(&ex.job, &ex.cfg, &ex.key, &ex.wire, &ex.window, &ex.setSHA, &ex.gsha, &ex.gjson)
		switch {
		case err == nil:
			var stored model.JobGuard
			if json.Unmarshal([]byte(ex.gjson), &stored) != nil {
				return model.ErrConflict
			}
			a, b := stored, cp.Guard
			a.CorrectionsSeen, b.CorrectionsSeen = nil, nil
			if ex.cfg != cp.ConfigID || ex.key != string(cp.Window.Key) || ex.wire != inputSHA || ex.window != string(windowJSON) || ex.setSHA != setSHA || !sameJSON(a, b) {
				return reasoned(model.ErrConflict, model.ReasonRequestConflict)
			}
			set, err := s.captureSetTx(ctx, c, ex.setSHA)
			if err != nil {
				return err
			}
			if set.raw != string(setJSON) {
				return reasoned(model.ErrConflict, model.ReasonRequestConflict)
			}
			ref = model.CaptureRef{WorkEpoch: cp.WorkEpoch, Guard: stored, GuardSHA256: ex.gsha, InputSHA256: inputSHA}
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		ep, err := loadEpoch(ctx, c, cp.WorkKey, cp.Epoch)
		if err != nil {
			return err
		}
		if ep.GuardSHA != "" {
			return reasoned(model.ErrConflict, model.ReasonRequestConflict) // the guard of an epoch is immutable
		}
		if !job.live(time.Now()) {
			return reasoned(model.ErrConflict, model.ReasonLeaseLost)
		}
		seen, err := correctionsAffectingTx(ctx, c, job.Space, cp.Guard.Sources)
		if err != nil {
			return err
		}
		g := cp.Guard
		g.CorrectionsSeen = append([]string{}, seen...)
		guardJSON, _ := json.Marshal(g)
		guardSHA := g.SHA256()
		if _, err := c.ExecContext(ctx, "UPDATE extraction_epochs SET guard_sha=?,guard_json=? WHERE work_key=? AND epoch=? AND guard_sha=''", guardSHA, string(guardJSON), cp.WorkKey, cp.Epoch); err != nil {
			return err
		}
		var exists int
		err = c.QueryRowContext(ctx, "SELECT 1 FROM extraction_window_sets WHERE sha256=?", setSHA).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = c.ExecContext(ctx, "INSERT INTO extraction_window_sets(sha256,window_set_json) VALUES(?,?)", setSHA, string(setJSON))
		}
		if err != nil {
			return err
		}
		set, err := s.captureSetTx(ctx, c, setSHA)
		if err != nil {
			return err
		}
		if set.raw != string(setJSON) {
			return capMismatch()
		}
		if _, err := c.ExecContext(ctx, `INSERT INTO extraction_captures(work_key,epoch,job_id,config_id,window_key,source_digest,window_set_digest,wire_sha256,wire_bytes,window_json,window_set_sha256,guard_sha,guard_json,created_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, cp.WorkKey, cp.Epoch, job.ID, cp.ConfigID, string(cp.Window.Key), g.SourceDigest, g.WindowSetDigest, inputSHA, len(cp.Input),
			string(windowJSON), setSHA, guardSHA, string(guardJSON), ts(time.Now())); err != nil {
			return err
		}
		blob := model.ArtifactBlob{SHA256: inputSHA, SpaceID: job.Space, Principal: job.Principal, Kind: artifactWindowInput, Body: cp.Input}
		ids, err := guardClosure(string(guardJSON))
		if err != nil {
			return err
		}
		for _, id := range ids {
			blob.SourceDeps = append(blob.SourceDeps, model.ArtifactRoot{Kind: "source_event", ID: id})
		}
		if err := s.putArtifactTx(ctx, c, auth, blob, model.EpochRoot(cp.WorkEpoch)); err != nil {
			return err
		}
		ref = model.CaptureRef{WorkEpoch: cp.WorkEpoch, Guard: g, GuardSHA256: guardSHA, InputSHA256: inputSHA}
		return nil
	})
	if err != nil {
		return model.CaptureRef{}, err
	}
	return ref, nil
}

type captureRow struct {
	jobID, cfg, key, srcDigest, setDigest, wire, window, setSHA, gsha, gjson string
	wireBytes                                                                int
}

// loadCaptureTx loads the stored capture of we for its owner. Rechecks need only the
// guard; the full window set is loaded separately only by LoadCapture.
func (s *Store) loadCaptureTx(ctx context.Context, c querier, auth model.Auth, we model.WorkEpoch, guardOnly bool) (captureRow, model.JobGuard, workRow, error) {
	var r captureRow
	var g model.JobGuard
	if err := we.Validate(); err != nil {
		return r, g, workRow{}, err
	}
	work, err := loadWork(ctx, c, we.WorkKey)
	if errors.Is(err, model.ErrNotFound) {
		return r, g, work, missingFor(auth)
	}
	if err != nil {
		return r, g, work, err
	}
	if work.Principal != auth.Principal {
		return r, g, work, model.ErrDenied
	}
	if err := s.authorizeSpace(ctx, auth, work.Space, false, we.WorkKey); err != nil {
		return r, g, work, err
	}
	if guardOnly {
		err = c.QueryRowContext(ctx, "SELECT guard_json FROM extraction_captures WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch).Scan(&r.gjson)
	} else {
		err = c.QueryRowContext(ctx, `SELECT job_id,config_id,window_key,source_digest,window_set_digest,wire_sha256,wire_bytes,window_json,window_set_sha256,guard_sha,guard_json
 FROM extraction_captures WHERE work_key=? AND epoch=?`, we.WorkKey, we.Epoch).
			Scan(&r.jobID, &r.cfg, &r.key, &r.srcDigest, &r.setDigest, &r.wire, &r.wireBytes, &r.window, &r.setSHA, &r.gsha, &r.gjson)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return r, g, work, model.ErrNotFound
	}
	if err != nil {
		return r, g, work, err
	}
	if err := json.Unmarshal([]byte(r.gjson), &g); err != nil {
		return r, g, work, err
	}
	return r, g, work, nil
}

func (s *Store) LoadCapture(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.WindowCapture, error) {
	var out model.WindowCapture
	var loadErr error
	err := s.snapshot(ctx, func(c querier) error {
		r, g, _, err := s.loadCaptureTx(ctx, c, auth, we, false)
		if err != nil {
			return err
		}
		out = model.WindowCapture{WorkEpoch: we, ConfigID: r.cfg, Guard: g}
		if json.Unmarshal([]byte(r.window), &out.Window) != nil {
			return model.ErrConflict
		}
		set, err := s.captureSetTx(ctx, c, r.setSHA)
		if err != nil {
			return err
		}
		out.WindowSet = copyWindows(set.windows)
		body, err := s.readArtifactTx(ctx, c, auth, r.wire, model.EpochRoot(we))
		switch {
		case err == nil:
			out.Input = body
		case errors.Is(err, model.ErrDeleted):
			loadErr = model.ErrDeleted // hash-only metadata stays; the text is gone
		default:
			return err
		}
		return nil
	})
	if err != nil {
		return model.WindowCapture{}, err
	}
	return out, loadErr
}

func (s *Store) RecheckCapture(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.CaptureCheck, error) {
	var out model.CaptureCheck
	err := s.snapshot(ctx, func(c querier) error {
		var err error
		out, err = s.recheckTx(ctx, c, auth, we)
		return err
	})
	return out, err
}

// recheckTx is RecheckCapture inside the caller's transaction.
func (s *Store) recheckTx(ctx context.Context, c querier, auth model.Auth, we model.WorkEpoch) (model.CaptureCheck, error) {
	out := model.CaptureCheck{WorkEpoch: we}
	err := func() error {
		_, g, work, err := s.loadCaptureTx(ctx, c, auth, we, true)
		if err != nil {
			return err
		}
		rs, err := s.readSourceTx(ctx, c, auth, work.Space, work.Conversation)
		if err != nil {
			return err
		}
		if r := guardVsSource(rs, g); r != "" {
			out.Reason = r
			return nil
		}
		byID := rs.byID()
		hashes := rs.partHashes()
		for _, gs := range g.Sources {
			pe, ok := byID[gs.EventID]
			if !ok || pe.Revision != gs.Revision {
				out.Reason = model.ReasonGuardSourceChanged
				return nil
			}
			for i, h := range gs.PartSHA256 {
				if h != "" && hashes[gs.EventID+"\x00"+strconv.Itoa(i)] != h {
					out.Reason = model.ReasonGuardSourceChanged
					return nil
				}
			}
		}
		now, err := correctionsAffectingTx(ctx, c, work.Space, g.Sources)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, id := range g.CorrectionsSeen {
			seen[id] = true
		}
		for _, id := range now {
			if !seen[id] {
				out.Reason = model.ReasonGuardCorrectionNew
				return nil
			}
		}
		return nil
	}()
	if err != nil {
		return model.CaptureCheck{}, err
	}
	out.Current = out.Reason == ""
	return out, nil
}
