package sqlite

// RFC-014 P2.2a source reads: manifests, slices, probes, scans and ordered observations.
//
// Every call is one short transaction with authorization (policy.SourceRead per path event) inside.
// A part the caller may not read is never cut out of a "smaller complete" manifest: the whole read
// is a denied status. Claude projects session dialogue in source order across compact boundaries;
// other providers project only the selected parent path. The probe is a conservative
// superset signal (leaf, every event's revision/deleted/denied flags, conversation state, binding
// identity) computed from metadata only, so a scan reads no bodies.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"sync/atomic"
	"unicode/utf8"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
)

var _ storage.SourceManifestReader = (*Store)(nil)
var _ storage.SourceObserver = (*Store)(nil)

type convRow struct {
	ID, Space, Provider, Origin, Leaf string
	Deleted                           bool
}

func loadConvRow(ctx context.Context, c querier, id string) (convRow, error) {
	var r convRow
	var del int
	err := c.QueryRowContext(ctx, "SELECT id,space_id,provider,origin,active_leaf_event_id,deleted FROM conversations WHERE id=?", id).
		Scan(&r.ID, &r.Space, &r.Provider, &r.Origin, &r.Leaf, &del)
	if errors.Is(err, sql.ErrNoRows) {
		return r, model.ErrNotFound
	}
	r.Deleted = del != 0
	return r, err
}

// gateDenied reports a SourceRead denial; any other failure (a cancelled context) is an error.
func (s *Store) gateDenied(ctx context.Context, auth model.Auth, space, object string) (bool, error) {
	err := s.authorize(ctx, auth, space, policy.SourceRead, object)
	if err == nil {
		return false, nil
	}
	if errors.Is(err, model.ErrDenied) {
		return true, nil
	}
	return false, err
}

// ---------------------------------------------------------------- visible parts (visible-parts/2)

type pathEvent struct {
	ID       string
	Revision int64
	Event    model.Event
	Raw      []byte
}

func (p pathEvent) visiblePart(i int) bool {
	if i < 0 || i >= len(p.Event.Parts) || !model.VisibleEvent(p.Event.Role, p.Event.Kind) {
		return false
	}
	pt := p.Event.Parts[i]
	return (pt.Kind == "text" || pt.Kind == "audio_transcription") && pt.Text != ""
}

// speaker is author.name of the source message, if any.
func (p pathEvent) speaker() *string {
	var m struct {
		Author struct {
			Name *string `json:"name"`
		} `json:"author"`
	}
	if json.Unmarshal(p.Raw, &m) != nil || m.Author.Name == nil || *m.Author.Name == "" {
		return nil
	}
	n := *m.Author.Name
	return &n
}

// ---------------------------------------------------------------- conversation signals and probe

type probeRes struct {
	SHA    string
	Status model.ReadStatus
	Reason model.ReasonCode
}

type convSignals struct {
	probeRes
	ConvDenied bool
	Unsettled  bool
	Ambiguous  bool
	Binding    model.TimeBinding
	BindingSHA string
	IDs        []string // every event of the conversation, for the gate re-check of a reused read
}

func importUnsettled(ctx context.Context, c querier, space, provider, origin string) (bool, error) {
	var n int
	err := c.QueryRowContext(ctx, "SELECT count(*) FROM import_runs WHERE space_id=? AND provider=? AND origin=? AND status IN ('running','failed')", space, provider, origin).Scan(&n)
	return n > 0, err
}

// signalsTx computes everything the probe depends on from metadata only. A failed import run of
// the origin is never settled automatically by a completed one: RecoverImport is
// the explicit operator step, requiring a later complete replay of that snapshot.
func (s *Store) signalsTx(ctx context.Context, c querier, auth model.Auth, conv convRow) (convSignals, error) {
	var sg convSignals
	var err error
	if sg.ConvDenied, err = s.gateDenied(ctx, auth, conv.Space, conv.ID); err != nil {
		return sg, err
	}
	type evRow struct {
		ID      string `json:"id"`
		Rev     int64  `json:"rev"`
		Deleted bool   `json:"deleted"`
		Denied  bool   `json:"denied"`
	}
	rows, err := c.QueryContext(ctx, "SELECT id,current_revision,deleted FROM events WHERE conversation_id=? ORDER BY id", conv.ID)
	if err != nil {
		return sg, err
	}
	var evs []evRow
	for rows.Next() {
		var e evRow
		var del int
		if err := rows.Scan(&e.ID, &e.Rev, &del); err != nil {
			rows.Close()
			return sg, err
		}
		e.Deleted = del != 0
		evs = append(evs, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return sg, err
	}
	rows.Close()
	anyDenied, leafDeleted := sg.ConvDenied, false
	sg.IDs = make([]string, len(evs))
	for i := range evs {
		sg.IDs[i] = evs[i].ID
		if evs[i].Denied, err = s.gateDenied(ctx, auth, conv.Space, evs[i].ID); err != nil {
			return sg, err
		}
		anyDenied = anyDenied || evs[i].Denied
		leafDeleted = leafDeleted || (evs[i].ID == conv.Leaf && evs[i].Deleted)
	}
	if sg.Unsettled, err = importUnsettled(ctx, c, conv.Space, conv.Provider, conv.Origin); err != nil {
		return sg, err
	}
	sg.Binding, sg.BindingSHA, err = effectiveBindingTx(ctx, c, conv.Space, conv.Provider, conv.Origin, conv.ID)
	if err != nil {
		if !errors.Is(err, model.ErrConflict) || model.ReasonOf(err) != model.ReasonBindingAmbiguous {
			return sg, err
		}
		sg.Ambiguous = true
	}
	switch {
	case anyDenied:
		sg.Status = model.ReadDenied
	case conv.Deleted || leafDeleted:
		sg.Status, sg.Reason = model.ReadTombstoned, model.ReasonSourceTombstoned
	case sg.Unsettled:
		sg.Status, sg.Reason = model.ReadUnavailable, model.ReasonImportUnsettled
		return sg, nil // no probe hash: no work is created for it
	case sg.Ambiguous:
		sg.Status, sg.Reason = model.ReadUnavailable, model.ReasonBindingAmbiguous
		return sg, nil
	default:
		sg.Status = model.ReadOK
	}
	bind := sg.BindingSHA
	if bind == "" {
		bind = "none"
	}
	b, _ := json.Marshal(struct {
		Leaf       string  `json:"leaf"`
		ConvDel    bool    `json:"conv_deleted"`
		ConvDenied bool    `json:"conv_denied"`
		Binding    string  `json:"binding"`
		Events     []evRow `json:"events"`
	}{conv.Leaf, conv.Deleted, sg.ConvDenied, bind, evs})
	domain := "probe/1\x00"
	if conv.Provider == "claude" {
		// A saved selected-path probe must not hide history after this reader upgrade.
		domain += "claude-session-ordinal/1\x00"
	}
	sum := sha256.Sum256(append([]byte(domain), b...))
	sg.SHA = hex.EncodeToString(sum[:])
	return sg, nil
}

// probeNowTx is the current probe of a conversation of space; exists is false for a missing one.
func (s *Store) probeNowTx(ctx context.Context, c querier, auth model.Auth, space, convID string) (probeRes, bool, error) {
	conv, err := loadConvRow(ctx, c, convID)
	if errors.Is(err, model.ErrNotFound) || err == nil && conv.Space != space {
		return probeRes{Status: model.ReadGone, Reason: model.ReasonSourceGone}, false, nil
	}
	if err != nil {
		return probeRes{}, false, err
	}
	sg, err := s.signalsTx(ctx, c, auth, conv)
	return sg.probeRes, true, err
}

// ---------------------------------------------------------------- authoritative read

type srcRead struct {
	Status   model.ReadStatus
	Reason   model.ReasonCode
	Conv     convRow
	Path     []pathEvent
	Manifest model.SourceManifest
	ix       *srcIndex // lookups derived once per read; shared by copies, read-only
}

// srcIndex holds the lookups of one read that every window of the conversation needs.
type srcIndex struct {
	byID   map[string]pathEvent
	zones  map[string]model.ManifestEvent
	hashes map[string]string
	sets   map[string]*verifiedSet // whole window sets already verified against this read
}

func (r srcRead) index() *srcIndex {
	if r.ix == nil {
		return &srcIndex{}
	}
	return r.ix
}

func (r srcRead) byID() map[string]pathEvent {
	ix := r.index()
	if ix.byID == nil {
		ix.byID = make(map[string]pathEvent, len(r.Path))
		for _, p := range r.Path {
			ix.byID[p.ID] = p
		}
	}
	return ix.byID
}

func (r srcRead) zones() map[string]model.ManifestEvent {
	ix := r.index()
	if ix.zones == nil {
		ix.zones = make(map[string]model.ManifestEvent, len(r.Manifest.Path))
		for _, e := range r.Manifest.Path {
			ix.zones[e.EventID] = e
		}
	}
	return ix.zones
}

func (r srcRead) partHashes() map[string]string {
	ix := r.index()
	if ix.hashes == nil {
		ix.hashes = make(map[string]string, len(r.Manifest.Parts))
		for _, p := range r.Manifest.Parts {
			ix.hashes[p.EventID+"\x00"+strconv.Itoa(p.PartIndex)] = p.TextSHA256
		}
	}
	return ix.hashes
}

// reuseStamp is everything a cached read depends on that can change. Events only
// ever gain revisions, gain tombstones or appear, so (count, sum of revisions, sum
// of deleted flags) moves on any change to any event of the conversation.
type reuseStamp struct {
	conv        convRow
	n, rev, del int64
	unsettled   bool
	binding     string
}

type reuseKey struct {
	s             *Store
	space, convID string
}

const reuseKind = "sqlite-source-read"

// SourceReads counts uncached reads (test hook).
var SourceReads atomic.Int64

type reuseEntryVal struct {
	stamp reuseStamp
	ids   []string
	rs    srcRead
}

func stampOf(ctx context.Context, c querier, conv convRow) (reuseStamp, bool, error) {
	st := reuseStamp{conv: conv}
	if err := c.QueryRowContext(ctx, "SELECT count(*),COALESCE(SUM(current_revision),0),COALESCE(SUM(deleted),0) FROM events WHERE conversation_id=?", conv.ID).Scan(&st.n, &st.rev, &st.del); err != nil {
		return st, false, err
	}
	var err error
	if st.unsettled, err = importUnsettled(ctx, c, conv.Space, conv.Provider, conv.Origin); err != nil {
		return st, false, err
	}
	_, st.binding, err = effectiveBindingTx(ctx, c, conv.Space, conv.Provider, conv.Origin, conv.ID)
	if err != nil {
		if errors.Is(err, model.ErrConflict) && model.ReasonOf(err) == model.ReasonBindingAmbiguous {
			return st, false, nil // never reused; the full read reports it
		}
		return st, false, err
	}
	return st, true, nil
}

// reusedRead returns the cached read of conv when the store still looks exactly as
// it did when the entry was made. Every call re-runs the policy gate for every event.
func (s *Store) reusedRead(ctx context.Context, c querier, auth model.Auth, conv convRow) (srcRead, bool, error) {
	scope := storage.SourceReuseFrom(ctx)
	if scope == nil {
		return srcRead{}, false, nil
	}
	v, ok := scope.Get(reuseKind, reuseKey{s, conv.Space, conv.ID})
	if !ok {
		return srcRead{}, false, nil
	}
	e := v.(*reuseEntryVal)
	now, ok, err := stampOf(ctx, c, conv)
	if err != nil || !ok || now != e.stamp {
		return srcRead{}, false, err
	}
	for _, id := range e.ids {
		if d, err := s.gateDenied(ctx, auth, conv.Space, id); err != nil {
			return srcRead{}, false, err
		} else if d {
			return srcRead{}, false, nil
		}
	}
	return e.rs, true, nil
}

// readSourceTx reads one conversation inside the caller's transaction.
func (s *Store) readSourceTx(ctx context.Context, c querier, auth model.Auth, space, convID string) (srcRead, error) {
	deny := srcRead{Status: model.ReadDenied}
	if d, err := s.gateDenied(ctx, auth, space, convID); err != nil {
		return srcRead{}, err
	} else if d {
		return deny, nil
	}
	conv, err := loadConvRow(ctx, c, convID)
	if errors.Is(err, model.ErrNotFound) || err == nil && conv.Space != space {
		// a conversation of another space looks exactly like a missing one
		return srcRead{Status: model.ReadGone, Reason: model.ReasonSourceGone}, nil
	}
	if err != nil {
		return srcRead{}, err
	}
	if rs, ok, err := s.reusedRead(ctx, c, auth, conv); err != nil {
		return srcRead{}, err
	} else if ok {
		return rs, nil
	}
	SourceReads.Add(1)
	var stamp reuseStamp
	stampOK := false
	if storage.SourceReuseFrom(ctx) != nil {
		if stamp, stampOK, err = stampOf(ctx, c, conv); err != nil {
			return srcRead{}, err
		}
	}
	out := srcRead{Conv: conv}
	sg, err := s.signalsTx(ctx, c, auth, conv)
	if err != nil {
		return srcRead{}, err
	}
	if sg.ConvDenied {
		return deny, nil
	}
	switch {
	case conv.Deleted:
		out.Status, out.Reason = model.ReadTombstoned, model.ReasonSourceTombstoned
		return out, nil
	case sg.Unsettled:
		out.Status, out.Reason = model.ReadUnavailable, model.ReasonImportUnsettled
		return out, nil
	case sg.Ambiguous:
		out.Status, out.Reason = model.ReadUnavailable, model.ReasonBindingAmbiguous
		return out, nil
	}
	path, st, reason, err := s.walkPath(ctx, c, auth, conv)
	if err != nil {
		return srcRead{}, err
	}
	if st != model.ReadOK {
		out.Status, out.Reason = st, reason
		return out, nil
	}
	m := model.SourceManifest{Version: model.ManifestVersion, SpaceID: conv.Space, ConversationID: conv.ID, ContextID: app.ConversationContextID(conv.ID),
		Provider: conv.Provider, Origin: conv.Origin, ActiveLeafEventID: conv.Leaf, ProjectionVersion: model.VisiblePartsVersion,
		TimeBindingSHA256: sg.BindingSHA, ProbeSHA256: sg.SHA, Path: []model.ManifestEvent{}}
	for _, pe := range path {
		ev := pe.Event
		me := model.ManifestEvent{EventID: pe.ID, Revision: pe.Revision, ParentEventID: ev.ParentID, Role: ev.Role, Ordinal: ev.Ordinal, Speaker: pe.speaker()}
		if ev.OccurredAt != nil {
			t := *ev.OccurredAt
			me.OccurredAt = &t
			me.Zone = sg.Binding.Zone
		}
		if ev.SourceTime != nil {
			st := *ev.SourceTime
			me.SourceTime = &st
			me.Zone = sg.Binding.Zone
		}
		m.Path = append(m.Path, me)
		for i, p := range ev.Parts {
			if pe.visiblePart(i) {
				m.Parts = append(m.Parts, model.ManifestPart{EventID: pe.ID, Revision: pe.Revision, PartIndex: i, Kind: p.Kind, TextBytes: len(p.Text), TextSHA256: shaHex([]byte(p.Text))})
			}
		}
	}
	m.SourceDigest = m.ComputeSourceDigest()
	out.Status, out.Path, out.Manifest, out.ix = model.ReadOK, path, m, &srcIndex{}
	if stampOK {
		storage.SourceReuseFrom(ctx).Put(reuseKind, reuseKey{s, conv.Space, conv.ID}, &reuseEntryVal{stamp: stamp, ids: sg.IDs, rs: out})
	}
	return out, nil
}

// walkPath selects Claude session dialogue or the other providers' active root -> leaf path.
// A denied event denies the whole read; a deleted one is tombstoned. A selected
// parent path that cannot be assembled is incomplete, never an empty manifest.
func (s *Store) walkPath(ctx context.Context, c querier, auth model.Auth, conv convRow) ([]pathEvent, model.ReadStatus, model.ReasonCode, error) {
	if conv.Provider == "claude" {
		return s.readClaudeSession(ctx, c, auth, conv)
	}
	var rev []pathEvent
	seen := map[string]bool{}
	if conv.Leaf == "" {
		// an unknown leaf is not proof of an empty path
		var n int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE conversation_id=?", conv.ID).Scan(&n); err != nil {
			return nil, "", "", err
		}
		if n > 0 {
			return nil, model.ReadUnavailable, model.ReasonSourceIncomplete, nil
		}
	}
	for id := conv.Leaf; id != ""; {
		if seen[id] {
			return nil, model.ReadUnavailable, model.ReasonSourceIncomplete, nil
		}
		seen[id] = true
		if d, err := s.gateDenied(ctx, auth, conv.Space, id); err != nil {
			return nil, "", "", err
		} else if d {
			return nil, model.ReadDenied, "", nil
		}
		var cid string
		var cur int64
		var del int
		err := c.QueryRowContext(ctx, "SELECT conversation_id,current_revision,deleted FROM events WHERE id=?", id).Scan(&cid, &cur, &del)
		if errors.Is(err, sql.ErrNoRows) || err == nil && cid != conv.ID {
			return nil, model.ReadUnavailable, model.ReasonSourceIncomplete, nil
		}
		if err != nil {
			return nil, "", "", err
		}
		if del != 0 {
			return nil, model.ReadTombstoned, model.ReasonSourceTombstoned, nil
		}
		var body, raw []byte
		err = c.QueryRowContext(ctx, "SELECT body,raw FROM event_revisions WHERE event_id=? AND revision=?", id, cur).Scan(&body, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.ReadUnavailable, model.ReasonSourceIncomplete, nil
		}
		if err != nil {
			return nil, "", "", err
		}
		var ev model.Event
		if json.Unmarshal(body, &ev) != nil || ev.ID != id {
			return nil, model.ReadUnavailable, model.ReasonSourceIncomplete, nil
		}
		ev.Revision = cur
		rev = append(rev, pathEvent{ID: id, Revision: cur, Event: ev, Raw: raw})
		id = ev.ParentID
	}
	path := make([]pathEvent, len(rev))
	for i, p := range rev {
		path[len(rev)-1-i] = p
	}
	return path, model.ReadOK, "", nil
}

// Claude's compact boundary has parentUuid=null; preserved messages can point
// back to it. Session history is therefore an ordered log, not one parent chain.
// Read each current event once; canonical identity already deduplicates preserved
// occurrences. Keep actual ParentID/times and the existing visible-parts filter.
func (s *Store) readClaudeSession(ctx context.Context, c querier, auth model.Auth, conv convRow) ([]pathEvent, model.ReadStatus, model.ReasonCode, error) {
	rows, err := c.QueryContext(ctx, `SELECT e.id,e.current_revision,e.deleted,r.body FROM events e
 LEFT JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
 WHERE e.conversation_id=?`, conv.ID)
	if err != nil {
		return nil, "", "", err
	}
	var path []pathEvent
	status, reason := model.ReadOK, model.ReasonCode("")
	for rows.Next() {
		var pe pathEvent
		var deleted int
		var body []byte
		if err = rows.Scan(&pe.ID, &pe.Revision, &deleted, &body); err != nil {
			break
		}
		if deleted != 0 {
			status, reason = model.ReadTombstoned, model.ReasonSourceTombstoned
			break
		}
		if json.Unmarshal(body, &pe.Event) != nil || pe.Event.ID != pe.ID {
			status, reason = model.ReadUnavailable, model.ReasonSourceIncomplete
			break
		}
		visible := false
		for i := range pe.Event.Parts {
			if pe.visiblePart(i) {
				visible = true
				break
			}
		}
		if visible {
			pe.Event.Revision = pe.Revision
			path = append(path, pe)
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil || status != model.ReadOK {
		return nil, status, reason, err
	}
	sort.Slice(path, func(i, j int) bool {
		if path[i].Event.Ordinal != path[j].Event.Ordinal {
			return path[i].Event.Ordinal < path[j].Event.Ordinal
		}
		return path[i].ID < path[j].ID
	})
	for i := range path {
		if denied, err := s.gateDenied(ctx, auth, conv.Space, path[i].ID); err != nil {
			return nil, "", "", err
		} else if denied {
			return nil, model.ReadDenied, "", nil
		}
		if err := c.QueryRowContext(ctx, "SELECT raw FROM event_revisions WHERE event_id=? AND revision=?", path[i].ID, path[i].Revision).Scan(&path[i].Raw); err != nil {
			return nil, "", "", err
		}
	}
	return path, model.ReadOK, "", nil
}

// ---------------------------------------------------------------- SourceManifestReader

func (s *Store) ReadManifest(ctx context.Context, auth model.Auth, space, conversationID string) (model.SourceManifest, model.ReadStatus, error) {
	var r srcRead
	err := s.snapshot(ctx, func(c querier) error {
		var err error
		r, err = s.readSourceTx(ctx, c, auth, space, conversationID)
		return err
	})
	if err != nil {
		return model.SourceManifest{}, model.ReadUnavailable, err
	}
	if r.Status != model.ReadOK {
		return model.SourceManifest{}, r.Status, nil
	}
	return r.Manifest, model.ReadOK, nil
}

func (s *Store) ReadSlice(ctx context.Context, auth model.Auth, sl model.WindowSlice) ([]byte, error) {
	if sl.EventID == "" || sl.PartIndex < 0 || sl.Start < 0 || sl.End <= sl.Start {
		return nil, model.ErrInvalid
	}
	var out []byte
	err := s.WithSliceReader(ctx, auth, func(read storage.SliceReader) error {
		var err error
		out, err = read(sl)
		return err
	})
	return out, err
}

// WithSliceReader shares one read snapshot and one source-membership check per
// conversation. Only path membership is reused; every slice checks its own
// authorization, current revision, body hash and byte boundaries.
func (s *Store) WithSliceReader(ctx context.Context, auth model.Auth, fn func(storage.SliceReader) error) error {
	return s.snapshot(ctx, func(c querier) error {
		return fn(s.sliceReader(ctx, c, auth))
	})
}

func (s *Store) sliceReader(ctx context.Context, c querier, auth model.Auth) storage.SliceReader {
	paths := map[string]*slicePath{}
	return func(sl model.WindowSlice) ([]byte, error) {
		if sl.EventID == "" || sl.PartIndex < 0 || sl.Start < 0 || sl.End <= sl.Start {
			return nil, model.ErrInvalid
		}
		var space, convID string
		var cur int64
		var del int
		err := c.QueryRowContext(ctx, "SELECT c.space_id,c.id,e.current_revision,e.deleted FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE e.id=?", sl.EventID).Scan(&space, &convID, &cur, &del)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, missingFor(auth)
		}
		if err != nil {
			return nil, err
		}
		if err := s.authorize(ctx, auth, space, policy.SourceRead, convID); err != nil {
			return nil, err
		}
		if err := s.authorize(ctx, auth, space, policy.SourceRead, sl.EventID); err != nil {
			return nil, err
		}
		if del != 0 {
			return nil, model.ErrDeleted
		}
		if sl.EventRevision != cur {
			return nil, reasoned(model.ErrConflict, model.ReasonGuardSourceChanged)
		}
		path, ok := paths[convID]
		if !ok {
			conv, err := loadConvRow(ctx, c, convID)
			if err != nil {
				return nil, err
			}
			path = s.scopedPath(ctx, c, conv)
			paths[convID] = path
		}
		on, err := path.contains(ctx, c, sl.EventID)
		if err != nil {
			return nil, err
		}
		if !on {
			return nil, reasoned(model.ErrConflict, model.ReasonGuardPathChanged)
		}
		var body, raw []byte
		if err := c.QueryRowContext(ctx, "SELECT body,raw FROM event_revisions WHERE event_id=? AND revision=?", sl.EventID, cur).Scan(&body, &raw); err != nil {
			return nil, reasoned(model.ErrConflict, model.ReasonGuardSourceChanged)
		}
		var ev model.Event
		if json.Unmarshal(body, &ev) != nil {
			return nil, reasoned(model.ErrConflict, model.ReasonGuardSourceChanged)
		}
		pe := pathEvent{ID: sl.EventID, Revision: cur, Event: ev, Raw: raw}
		if ev.Role != sl.Role || !pe.visiblePart(sl.PartIndex) {
			return nil, reasoned(model.ErrConflict, model.ReasonGuardSourceChanged)
		}
		text := ev.Parts[sl.PartIndex].Text
		if shaHex([]byte(text)) != sl.PartSHA256 {
			return nil, reasoned(model.ErrConflict, model.ReasonGuardSourceChanged)
		}
		if sl.End > len(text) || !runeBoundary(text, sl.Start) || !runeBoundary(text, sl.End) {
			return nil, model.ErrInvalid
		}
		return []byte(text[sl.Start:sl.End]), nil
	}
}

const pathKind = "sqlite-slice-path"

type pathEntry struct {
	stamp reuseStamp
	path  *slicePath
}

// scopedPath shares source membership between the slice readers of a reuse scope.
// Parent paths are walked lazily; Claude admits eligible events anywhere in the session.
// Any revision, tombstone, event, leaf or binding change resets the snapshot-local check.
func (s *Store) scopedPath(ctx context.Context, c querier, conv convRow) *slicePath {
	fresh := &slicePath{conversation: conv.ID, next: conv.Leaf, ids: map[string]bool{}, session: conv.Provider == "claude"}
	scope := storage.SourceReuseFrom(ctx)
	if scope == nil {
		return fresh
	}
	now, ok, err := stampOf(ctx, c, conv)
	if err != nil || !ok {
		return fresh
	}
	key := reuseKey{s, conv.Space, conv.ID}
	if v, ok := scope.Get(pathKind, key); ok {
		if e := v.(*pathEntry); e.stamp == now && e.path.err == nil {
			return e.path
		}
	}
	scope.Put(pathKind, key, &pathEntry{stamp: now, path: fresh})
	return fresh
}

func runeBoundary(text string, i int) bool {
	return i == 0 || i == len(text) || utf8.RuneStart(text[i])
}

// Advance from leaf to root only as far as requested, retaining visited IDs
// inside this snapshot. Even out-of-order reads visit each parent at most once.
type slicePath struct {
	conversation, next string
	ids                map[string]bool
	err                error
	session            bool
}

func (p *slicePath) contains(ctx context.Context, c querier, id string) (bool, error) {
	if p.session {
		// sliceReader already resolved this event in this conversation; its role,
		// visible part, current revision, hash and permissions are checked there.
		return true, nil
	}
	if p.ids[id] {
		return true, nil
	}
	for p.next != "" {
		cur := p.next
		if cur == id {
			return true, nil
		}
		if p.ids[cur] {
			p.next = ""
			break
		}
		p.ids[cur] = true
		var parent sql.NullString
		err := c.QueryRowContext(ctx, `SELECT json_extract(r.body,'$.parent_id') FROM events e JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision WHERE e.id=? AND e.conversation_id=?`, cur, p.conversation).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) {
			p.next = ""
			break
		}
		if err != nil {
			p.err = err
			p.next = ""
			break
		}
		p.next = parent.String
	}
	return false, p.err
}

// ---------------------------------------------------------------- scans

func clampLimit(v, def, max int) int {
	if v <= 0 {
		v = def
	}
	if v > max {
		v = max
	}
	return v
}

func (s *Store) probeConv(ctx context.Context, c querier, auth model.Auth, conv convRow) (model.ConversationProbe, error) {
	sg, err := s.signalsTx(ctx, c, auth, conv)
	return model.ConversationProbe{ConversationID: conv.ID, Provider: conv.Provider, Origin: conv.Origin, ProbeSHA256: sg.SHA, Status: sg.Status, Reason: sg.Reason}, err
}

// convPage returns up to n conversations of space after id.
func convPage(ctx context.Context, c querier, space, after string, n int) ([]convRow, error) {
	rows, err := c.QueryContext(ctx, "SELECT id,space_id,provider,origin,active_leaf_event_id,deleted FROM conversations WHERE space_id=? AND id>? ORDER BY id LIMIT ?", space, after, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []convRow
	for rows.Next() {
		var r convRow
		var del int
		if err := rows.Scan(&r.ID, &r.Space, &r.Provider, &r.Origin, &r.Leaf, &del); err != nil {
			return nil, err
		}
		r.Deleted = del != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListConversationProbes is a NON-authoritative page API: a hint, never a completeness proof.
func (s *Store) ListConversationProbes(ctx context.Context, auth model.Auth, space string, cur string, limit int) ([]model.ConversationProbe, string, error) {
	limit = clampLimit(limit, 100, 1000)
	if err := s.authorize(ctx, auth, space, policy.SourceRead, space); err != nil {
		return nil, "", err
	}
	var out []model.ConversationProbe
	next := ""
	err := s.snapshot(ctx, func(c querier) error {
		page, err := convPage(ctx, c, space, cur, limit+1)
		if err != nil {
			return err
		}
		if len(page) > limit {
			page = page[:limit]
			next = page[len(page)-1].ID
		}
		for _, conv := range page {
			p, err := s.probeConv(ctx, c, auth, conv)
			if err != nil {
				return err
			}
			out = append(out, p)
		}
		return nil
	})
	return out, next, err
}

// ScanProbes reads the whole scope in ONE read snapshot (paging is internal), so a branch switch
// or revocation during the scan cannot produce a mix of old and new states.
func (s *Store) ScanProbes(ctx context.Context, auth model.Auth, space string, lim model.ProbeScanLimits) (model.ProbeScan, error) {
	if err := s.authorize(ctx, auth, space, policy.SourceRead, space); err != nil {
		return model.ProbeScan{}, err
	}
	maxConv := clampLimit(lim.MaxConversations, model.DefaultScanConversations, model.MaxScanConversations)
	maxEv := clampLimit(lim.MaxEvents, model.DefaultScanEvents, model.MaxScanEvents)
	out := model.ProbeScan{SpaceID: space, Complete: true}
	err := s.snapshot(ctx, func(c querier) error {
		var err error
		if out.CorpusWM, out.ControlWM, err = readWatermarks(ctx, c); err != nil {
			return err
		}
		nConv, nEv, after := 0, 0, ""
		for {
			page, err := convPage(ctx, c, space, after, 500)
			if err != nil {
				return err
			}
			if len(page) == 0 {
				return nil
			}
			for _, conv := range page {
				var n int
				if err := c.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE conversation_id=?", conv.ID).Scan(&n); err != nil {
					return err
				}
				nConv++
				nEv += n
				if nConv > maxConv || nEv > maxEv {
					out.Complete, out.Reason, out.Probes = false, model.ReasonScanTooLarge, nil
					return nil
				}
				p, err := s.probeConv(ctx, c, auth, conv)
				if err != nil {
					return err
				}
				out.Probes = append(out.Probes, p)
				after = conv.ID
			}
		}
	})
	if err != nil {
		return model.ProbeScan{}, err
	}
	return out, nil
}

// DiffProbes compares a scan with the caller's stored last probes. Missing is never reported for an
// incomplete scan, and a conversation already recorded gone/tombstoned is not reported again.
func (s *Store) DiffProbes(ctx context.Context, auth model.Auth, space string, scan model.ProbeScan) (model.ScanDiff, error) {
	if scan.SpaceID != space {
		return model.ScanDiff{}, model.ErrInvalid
	}
	if err := s.authorizeSpace(ctx, auth, space, false, space); err != nil {
		return model.ScanDiff{}, err
	}
	type known struct{ sha, status, reason, source string }
	ks := map[string]known{}
	err := s.snapshot(ctx, func(c querier) error {
		rows, err := c.QueryContext(ctx, "SELECT conversation_id,last_probe_sha,last_probe_status,last_probe_reason,source_status FROM extraction_progress WHERE space_id=? AND principal=?", space, auth.Principal)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var k known
			if err := rows.Scan(&id, &k.sha, &k.status, &k.reason, &k.source); err != nil {
				return err
			}
			ks[id] = k
		}
		return rows.Err()
	})
	if err != nil {
		return model.ScanDiff{}, err
	}
	var d model.ScanDiff
	listed := map[string]bool{}
	for _, p := range scan.Probes {
		listed[p.ConversationID] = true
		k, ok := ks[p.ConversationID]
		switch {
		case p.Reason == model.ReasonImportUnsettled:
			d.Unsettled = append(d.Unsettled, p.ConversationID)
		case !ok:
			d.New = append(d.New, p.ConversationID)
		case k.sha != p.ProbeSHA256 || k.status != string(p.Status) || k.reason != string(p.Reason):
			d.Changed = append(d.Changed, p.ConversationID)
		default:
			d.Unchanged++
		}
	}
	if scan.Complete {
		for id, k := range ks {
			if !listed[id] && k.source != string(model.ReadGone) && k.source != string(model.ReadTombstoned) {
				d.Missing = append(d.Missing, id)
			}
		}
	}
	sort.Strings(d.New)
	sort.Strings(d.Changed)
	sort.Strings(d.Missing)
	sort.Strings(d.Unsettled)
	return d, nil
}

// ---------------------------------------------------------------- observations

// issueSeqTx hands out the next monotonic observation number of (space, principal). The floor is the
// largest seq ever recorded for the caller, so numbers recorded by P2.1 callers stay below it.
func issueSeqTx(ctx context.Context, c querier, space, principal string) (int64, error) {
	var counter, recorded int64
	if err := c.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM extraction_observe_seq WHERE space_id=? AND principal=?", space, principal).Scan(&counter); err != nil {
		return 0, err
	}
	if err := c.QueryRowContext(ctx, "SELECT COALESCE(MAX(MAX(observed_seq),MAX(status_seq)),0) FROM extraction_progress WHERE space_id=? AND principal=?", space, principal).Scan(&recorded); err != nil {
		return 0, err
	}
	next := max(counter, recorded) + 1
	_, err := c.ExecContext(ctx, `INSERT INTO extraction_observe_seq(space_id,principal,seq) VALUES(?,?,?)
 ON CONFLICT(space_id,principal) DO UPDATE SET seq=excluded.seq`, space, principal, next)
	return next, err
}

// raiseSeqFloorTx makes sure the counter is never below a seq that was recorded.
func raiseSeqFloorTx(ctx context.Context, c querier, space, principal string, seq int64) error {
	_, err := c.ExecContext(ctx, `INSERT INTO extraction_observe_seq(space_id,principal,seq) VALUES(?,?,?)
 ON CONFLICT(space_id,principal) DO UPDATE SET seq=MAX(seq,excluded.seq)`, space, principal, seq)
	return err
}

// ReadObservation reads the conversation and issues its Seq in ONE BEGIN IMMEDIATE transaction.
func (s *Store) ReadObservation(ctx context.Context, auth model.Auth, space, conversationID string) (model.Observation, error) {
	var obs model.Observation
	err := s.txn(ctx, "observe_read", func(c querier) error {
		if err := s.authorizeSpace(ctx, auth, space, true, conversationID); err != nil {
			return err
		}
		r, err := s.readSourceTx(ctx, c, auth, space, conversationID)
		if err != nil {
			return err
		}
		seq, err := issueSeqTx(ctx, c, space, auth.Principal)
		if err != nil {
			return err
		}
		obs = model.Observation{Status: r.Status, Reason: r.Reason, Seq: seq}
		if r.Status == model.ReadOK {
			obs.Manifest = r.Manifest
		}
		return nil
	})
	if err != nil {
		return model.Observation{}, err
	}
	return obs, nil
}

// CorrectionsAffecting returns ids (no text) of the space's corrections whose guarded set overlaps
// the events of sources (event-level, conservative).
func (s *Store) CorrectionsAffecting(ctx context.Context, auth model.Auth, space string, sources []model.GuardSource) ([]string, error) {
	if err := s.authorizeSpace(ctx, auth, space, false, space); err != nil {
		return nil, err
	}
	var out []string
	err := s.snapshot(ctx, func(c querier) error {
		var err error
		out, err = correctionsAffectingTx(ctx, c, space, sources)
		return err
	})
	return out, err
}

func correctionsAffectingTx(ctx context.Context, c querier, space string, sources []model.GuardSource) ([]string, error) {
	roots := make([]model.EvidenceRef, 0, len(sources))
	for _, g := range sources {
		roots = append(roots, model.EvidenceRef{Event: &model.SourceRef{EventID: g.EventID, Revision: g.Revision}})
	}
	hits, err := guardOverlaps(ctx, c, space, roots, nil)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.ID)
	}
	sort.Strings(ids)
	return ids, nil
}
