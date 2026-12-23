package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
)

var _ storage.IndexStore = (*Store)(nil)

// querier is the read surface shared by *sql.DB and *sql.Tx.
type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func bumpWatermark(ctx context.Context, q querier, name string) error {
	_, err := q.ExecContext(ctx, "UPDATE watermarks SET value=value+1 WHERE name=?", name)
	return err
}

func readWatermarks(ctx context.Context, q querier) (corpus, control int64, err error) {
	err = q.QueryRowContext(ctx, `SELECT (SELECT value FROM watermarks WHERE name='corpus'),(SELECT value FROM watermarks WHERE name='control')`).Scan(&corpus, &control)
	return
}

// failInterruptedGenerations runs on Open: a building generation has unknown completeness.
func (s *Store) failInterruptedGenerations(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "UPDATE generations SET state='failed',fail_reason='interrupted' WHERE state='building'")
	return err
}

func (s *Store) mutateAuth(ctx context.Context, auth model.Auth, space, object string) error {
	if err := s.ready(); err != nil {
		return err
	}
	return s.authorize(ctx, auth, space, policy.IndexRebuild, object)
}

func (s *Store) readAuth(ctx context.Context, auth model.Auth, space, object string) error {
	if err := s.ready(); err != nil {
		return err
	}
	return s.authorize(ctx, auth, space, policy.SourceSearch, object)
}

// vecTable is the sanitized per-generation vec0 table name.
func vecTable(gen string) string { return genTable("vec_g_", evidenceSlot(gen)) }

// ftsTable is the sanitized per-generation FTS5 table name.
func ftsTable(gen string) string { return genTable("fts_g_", evidenceSlot(gen)) }

func genTable(prefix, gen string) string {
	var b strings.Builder
	b.WriteString(prefix)
	for _, r := range strings.ToLower(gen) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			fmt.Fprintf(&b, "_%x_", r)
		}
	}
	return b.String()
}

func hexSHA(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func encodeVec(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

// ---- profiles ----

func (s *Store) PutProjectionProfile(ctx context.Context, auth model.Auth, p model.ProjectionProfile) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if p.ID == "" || p.ID != model.ProjectionProfileID(p) {
		return fmt.Errorf("projection profile id missing or wrong: %w", model.ErrInvalid)
	}
	if p.Stemmers == nil {
		p.Stemmers = []string{} // nil and [] share one ID, so they share one stored spec
	}
	return s.putProfile(ctx, auth, "projection_profiles", p.ID, p)
}

func (s *Store) PutEmbeddingProfile(ctx context.Context, auth model.Auth, p model.EmbeddingProfile) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if p.ID == "" || p.ID != model.EmbeddingProfileID(p) {
		return fmt.Errorf("embedding profile id missing or wrong: %w", model.ErrInvalid)
	}
	return s.putProfile(ctx, auth, "embedding_profiles", p.ID, p)
}

func (s *Store) putProfile(ctx context.Context, auth model.Auth, table, id string, v any) error {
	spec, err := json.Marshal(v)
	if err != nil {
		return err
	}
	defer s.lockPrimary(ctx)()
	if err := s.mutateAuth(ctx, auth, "", id); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var old string
	err = tx.QueryRowContext(ctx, "SELECT spec FROM "+table+" WHERE id=?", id).Scan(&old)
	switch {
	case err == nil:
		if old != string(spec) {
			return model.ErrConflict
		}
		return nil
	case errors.Is(err, sql.ErrNoRows):
	default:
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+"(id,spec) VALUES(?,?)", id, string(spec)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) openProfile(ctx context.Context, auth model.Auth, space, table, id string, out any) error {
	return s.readerSnapshot(ctx, func(q querier) error {
		if err := s.readAuth(ctx, auth, space, id); err != nil {
			return err
		}
		return loadProfile(ctx, q, table, id, out)
	})
}

func loadProfile(ctx context.Context, q querier, table, id string, out any) error {
	var spec string
	err := q.QueryRowContext(ctx, "SELECT spec FROM "+table+" WHERE id=?", id).Scan(&spec)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ErrNotFound
	}
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(spec), out)
}

func (s *Store) OpenProjectionProfile(ctx context.Context, auth model.Auth, space, id string) (model.ProjectionProfile, error) {
	var p model.ProjectionProfile
	err := s.openProfile(ctx, auth, space, "projection_profiles", id, &p)
	return p, err
}

func (s *Store) OpenEmbeddingProfile(ctx context.Context, auth model.Auth, space, id string) (model.EmbeddingProfile, error) {
	var p model.EmbeddingProfile
	err := s.openProfile(ctx, auth, space, "embedding_profiles", id, &p)
	return p, err
}

// ---- generations ----

const genCols = "id,space_id,kind,state,projection_profile_id,embedding_profile_id,corpus_wm,control_wm,documents,vectors,fail_reason,created_at,ready_at,memory_wm,manifest_sha256,embedding_input_policy"

func scanGen(row *sql.Row) (model.GenerationManifest, error) {
	var m model.GenerationManifest
	var kind, created string
	var docs, vecs sql.NullInt64
	var ready sql.NullString
	err := row.Scan(&m.ID, &m.SpaceID, &kind, &m.State, &m.ProjectionProfileID, &m.EmbeddingProfileID, &m.CorpusWatermark, &m.ControlWatermark, &docs, &vecs, &m.FailReason, &created, &ready, &m.MemoryWatermark, &m.ManifestSHA256, &m.EmbeddingInputPolicy)
	if errors.Is(err, sql.ErrNoRows) {
		return m, model.ErrNotFound
	}
	if err != nil {
		return m, err
	}
	m.Kind = model.GenerationKind(kind)
	if docs.Valid {
		m.Documents = &docs.Int64
	}
	if vecs.Valid {
		m.Vectors = &vecs.Int64
	}
	if t, e := time.Parse(time.RFC3339Nano, created); e == nil {
		m.CreatedAt = t
	}
	if ready.Valid {
		if t, e := time.Parse(time.RFC3339Nano, ready.String); e == nil {
			m.ReadyAt = &t
		}
	}
	return m, nil
}

// loadGen returns the generation; one that belongs to another space is a conflict.
func loadGen(ctx context.Context, q querier, space, gen string) (model.GenerationManifest, error) {
	m, err := scanGen(q.QueryRowContext(ctx, "SELECT "+genCols+" FROM generations WHERE id=? AND state<>'spare'", gen))
	if err != nil {
		return m, err
	}
	if m.SpaceID != space {
		return model.GenerationManifest{}, fmt.Errorf("generation belongs to another space: %w", model.ErrConflict)
	}
	return m, nil
}

func (s *Store) BeginGeneration(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind, projectionID, embeddingID string) (model.GenerationManifest, error) {
	if space == "" {
		return model.GenerationManifest{}, model.ErrInvalid
	}
	switch kind {
	case model.GenerationLexical, model.GenerationBeliefLexical:
		if embeddingID != "" {
			return model.GenerationManifest{}, fmt.Errorf("lexical generation takes no embedding profile: %w", model.ErrInvalid)
		}
	case model.GenerationVector, model.GenerationBeliefVector:
		if embeddingID == "" {
			return model.GenerationManifest{}, fmt.Errorf("vector generation needs an embedding profile: %w", model.ErrInvalid)
		}
	default:
		return model.GenerationManifest{}, model.ErrInvalid
	}
	defer s.lockPrimary(ctx)()
	if err := s.mutateAuth(ctx, auth, space, ""); err != nil {
		return model.GenerationManifest{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.GenerationManifest{}, err
	}
	defer tx.Rollback()
	var pp model.ProjectionProfile
	if err := loadProfile(ctx, tx, "projection_profiles", projectionID, &pp); err != nil {
		return model.GenerationManifest{}, err
	}
	id := app.NewID("gen")
	if lexicalIndexKind(kind) {
		if _, err := tx.ExecContext(ctx, "CREATE VIRTUAL TABLE "+ftsTable(id)+" USING fts5(lexical_text, tokenize='unicode61 remove_diacritics 0')"); err != nil {
			return model.GenerationManifest{}, err
		}
	}
	if vectorIndexKind(kind) {
		var ep model.EmbeddingProfile
		if err := loadProfile(ctx, tx, "embedding_profiles", embeddingID, &ep); err != nil {
			return model.GenerationManifest{}, err
		}
		metric := ""
		switch {
		case ep.Metric == "cosine":
			metric = " distance_metric=cosine"
		case ep.Metric == "l2":
		default:
			return model.GenerationManifest{}, fmt.Errorf("metric %q is not supported by vector generations: %w", ep.Metric, model.ErrInvalid)
		}
		ddl := fmt.Sprintf("CREATE VIRTUAL TABLE %s USING vec0(doc_rowid INTEGER PRIMARY KEY, embedding float[%d]%s)", vecTable(id), ep.Dimensions, metric)
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return model.GenerationManifest{}, err
		}
	}
	corpus, control, err := readWatermarks(ctx, tx)
	if err != nil {
		return model.GenerationManifest{}, err
	}
	var memory int64
	if beliefIndexKind(kind) {
		memory, _, err = readMemoryControl(ctx, tx)
		if err != nil {
			return model.GenerationManifest{}, err
		}
	}
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `INSERT INTO generations(id,space_id,kind,state,projection_profile_id,embedding_profile_id,corpus_wm,control_wm,created_at,memory_wm)
 VALUES(?,?,?,?,?,?,?,?,?,?)`, id, space, string(kind), model.GenerationBuilding, projectionID, embeddingID, corpus, control, now.Format(time.RFC3339Nano), memory); err != nil {
		return model.GenerationManifest{}, err
	}
	if !beliefIndexKind(kind) && s.gate == nil {
		head, err := changeHead(ctx, tx, space)
		if err != nil {
			return model.GenerationManifest{}, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO evidence_copies(slot,generation_id,applied,target) VALUES(?,?,-1,?)", id, id, head); err != nil {
			return model.GenerationManifest{}, err
		}
	}
	m, err := loadGen(ctx, tx, space, id)
	if err != nil {
		return m, err
	}
	if err := tx.Commit(); err != nil {
		return model.GenerationManifest{}, err
	}
	return m, nil
}

func (s *Store) ActiveGeneration(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind) (m model.GenerationManifest, err error) {
	err = s.readerSnapshot(ctx, func(q querier) error {
		if err := s.readAuth(ctx, auth, space, ""); err != nil {
			return err
		}
		var err error
		m, err = scanGen(q.QueryRowContext(ctx, "SELECT "+genCols+" FROM generations WHERE id=(SELECT generation_id FROM active_generations WHERE space_id=? AND kind=?)", space, string(kind)))
		return err
	})
	return m, err
}

func (s *Store) OpenGeneration(ctx context.Context, auth model.Auth, space, gen string) (m model.GenerationManifest, err error) {
	err = s.readerSnapshot(ctx, func(q querier) error {
		if err := s.readAuth(ctx, auth, space, gen); err != nil {
			return err
		}
		var err error
		m, err = loadGen(ctx, q, space, gen)
		return err
	})
	return m, err
}

func (s *Store) Watermarks(ctx context.Context, auth model.Auth, space string) (corpus, control int64, err error) {
	err = s.readerSnapshot(ctx, func(q querier) error {
		if err := s.readAuth(ctx, auth, space, ""); err != nil {
			return err
		}
		var err error
		corpus, control, err = readWatermarks(ctx, q)
		return err
	})
	return corpus, control, err
}

func (s *Store) FailGeneration(ctx context.Context, auth model.Auth, space, gen, reason string) error {
	defer s.lockPrimary(ctx)()
	if err := s.mutateAuth(ctx, auth, space, gen); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	m, err := loadGen(ctx, tx, space, gen)
	if err != nil {
		return err
	}
	if m.State != model.GenerationBuilding {
		return model.ErrConflict
	}
	if _, err := tx.ExecContext(ctx, "UPDATE generations SET state='failed',fail_reason=? WHERE id=?", reason, gen); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeleteGeneration(ctx context.Context, auth model.Auth, space, gen string) error {
	defer s.lockPrimary(ctx)()
	if err := s.mutateAuth(ctx, auth, space, gen); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	m, err := loadGen(ctx, tx, space, gen)
	if err != nil {
		return err
	}
	if m.State != model.GenerationFailed && m.State != model.GenerationRetired {
		return model.ErrConflict
	}
	if err := deleteGenerationRows(ctx, tx, gen, m.Kind); err != nil {
		return err
	}
	return tx.Commit()
}

func deleteGenerationRows(ctx context.Context, tx *sql.Tx, gen string, kind model.GenerationKind) error {
	for _, q := range []string{
		"DELETE FROM index_document_spans WHERE doc_rowid IN (SELECT rowid FROM index_documents WHERE generation_id=?)",
		"DELETE FROM index_document_memory WHERE doc_rowid IN (SELECT rowid FROM index_documents WHERE generation_id=?)",
		"DELETE FROM index_document_roots WHERE doc_rowid IN (SELECT rowid FROM index_documents WHERE generation_id=?)",
		"DELETE FROM index_documents WHERE generation_id=?",
	} {
		if _, err := tx.ExecContext(ctx, q, evidenceSlot(gen)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM evidence_copies WHERE generation_id=?", gen); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM generations WHERE id=?", gen); err != nil {
		return err
	}
	if lexicalIndexKind(kind) {
		if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS "+ftsTable(gen)); err != nil {
			return err
		}
	}
	if vectorIndexKind(kind) {
		if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS "+vecTable(gen)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) PublishGeneration(ctx context.Context, auth model.Auth, space, gen, expectedActive string, seal model.Seal) error {
	defer s.lockPrimary(ctx)()
	if err := s.mutateAuth(ctx, auth, space, gen); err != nil {
		return err
	}
	if !seal.ScanComplete {
		return fmt.Errorf("scan completeness unknown: %w", model.ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	m, err := loadGen(ctx, tx, space, gen)
	if err != nil {
		return err
	}
	if m.State != model.GenerationBuilding {
		return fmt.Errorf("generation is not building: %w", model.ErrConflict)
	}
	corpus, control, err := readWatermarks(ctx, tx)
	if err != nil {
		return err
	}
	expected := m.CorpusWatermark
	if beliefIndexKind(m.Kind) {
		corpus, control, err = readMemoryControl(ctx, tx)
		if err != nil {
			return err
		}
		expected = m.MemoryWatermark
	}
	if corpus != expected || control != m.ControlWatermark {
		return fmt.Errorf("source changed during build: %w", model.ErrConflict)
	}
	var active string
	err = tx.QueryRowContext(ctx, "SELECT generation_id FROM active_generations WHERE space_id=? AND kind=?", space, string(m.Kind)).Scan(&active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if active != expectedActive {
		return fmt.Errorf("active generation changed: %w", model.ErrConflict)
	}
	var docs, vecs int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM index_documents WHERE generation_id=?", evidenceSlot(gen)).Scan(&docs); err != nil {
		return err
	}
	if docs != seal.Documents {
		return fmt.Errorf("document count differs from seal: %w", model.ErrConflict)
	}
	if vectorIndexKind(m.Kind) {
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+vecTable(gen)).Scan(&vecs); err != nil {
			return err
		}
		if vecs != docs || seal.Vectors != vecs {
			return fmt.Errorf("every document needs exactly one vector: %w", model.ErrConflict)
		}
	} else if seal.Vectors != 0 {
		return fmt.Errorf("lexical generation has no vectors: %w", model.ErrInvalid)
	}
	if !beliefIndexKind(m.Kind) && s.gate == nil {
		head, err := changeHead(ctx, tx, space)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "UPDATE evidence_copies SET applied=target WHERE generation_id=? AND target=?", gen, head)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return model.ErrConflict
		}
		for _, b := range seal.ManifestBuckets {
			if b.Docs == 0 && b.Bucket != 0 {
				_, err = tx.ExecContext(ctx, "DELETE FROM evidence_manifest_buckets WHERE slot=? AND bucket=?", evidenceSlot(gen), b.Bucket)
			} else {
				_, err = tx.ExecContext(ctx, `INSERT INTO evidence_manifest_buckets(slot,bucket,sha256,docs) VALUES(?,?,?,?)
				ON CONFLICT(slot,bucket) DO UPDATE SET sha256=excluded.sha256,docs=excluded.docs`, evidenceSlot(gen), b.Bucket, b.SHA256, b.Docs)
			}
			if err != nil {
				return err
			}
		}
	}
	if active != "" {
		if _, err := tx.ExecContext(ctx, "UPDATE generations SET state='retired' WHERE id=?", active); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE generations SET state='ready',ready_at=?,documents=?,vectors=?,manifest_sha256=?,embedding_input_policy=? WHERE id=?", time.Now().UTC().Format(time.RFC3339Nano), docs, vecs, seal.ManifestSHA256, seal.EmbeddingInputPolicy, gen); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO active_generations(space_id,kind,generation_id) VALUES(?,?,?) ON CONFLICT(space_id,kind) DO UPDATE SET generation_id=excluded.generation_id", space, string(m.Kind), gen); err != nil {
		return err
	}
	// Keep the exact generation the new pointer replaced. Existing pinned readers
	// may still use it. GC and the pointer change commit or roll back together.
	spare := ""
	if seal.RetainSpare && !beliefIndexKind(m.Kind) && s.gate == nil {
		err := tx.QueryRowContext(ctx, `SELECT g.id FROM generations g JOIN evidence_copies c ON c.generation_id=g.id
   WHERE g.space_id=? AND g.kind=? AND g.state IN ('retired','spare') AND g.id<>? AND g.projection_profile_id=?
   AND g.embedding_profile_id=? AND g.embedding_input_policy=? AND c.applied>=0
   ORDER BY c.applied DESC,g.id LIMIT 1`, space, m.Kind, active, m.ProjectionProfileID, m.EmbeddingProfileID, seal.EmbeddingInputPolicy).Scan(&spare)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if spare != "" {
			if _, err := tx.ExecContext(ctx, "UPDATE generations SET state='spare' WHERE id=?", spare); err != nil {
				return err
			}
		}
	}
	for {
		var obsolete string
		err := tx.QueryRowContext(ctx, `SELECT id FROM generations WHERE space_id=? AND kind=? AND id NOT IN (?,?)
    AND (state IN ('retired','spare') OR (state='failed' AND instr(id,'~')>0)) LIMIT 1`, space, m.Kind, active, spare).Scan(&obsolete)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		if err = deleteGenerationRows(ctx, tx, obsolete, m.Kind); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err == nil && s.ownerRAM != nil && s.ownerRAM.space == space && m.Kind == model.GenerationVector {
		s.ownerRAM.invalidate(false)
	}
	return err
}

// ---- sources ----

// currentEvent is the access-relevant state of an event inside a transaction.
type currentEvent struct {
	space   string
	current int64
	deleted bool
}

func loadEvent(ctx context.Context, q querier, id string) (currentEvent, error) {
	var ev currentEvent
	var d, cd, tomb int
	err := q.QueryRowContext(ctx, `SELECT c.space_id,e.current_revision,e.deleted,c.deleted,
 (SELECT count(*) FROM tombstones t WHERE t.kind='event' AND t.id=e.id)
 FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE e.id=?`, id).Scan(&ev.space, &ev.current, &d, &cd, &tomb)
	ev.deleted = d != 0 || cd != 0 || tomb != 0
	return ev, err
}

func loadParts(ctx context.Context, q querier, id string, rev int64) (model.Event, error) {
	var body []byte
	var e model.Event
	if err := q.QueryRowContext(ctx, "SELECT body FROM event_revisions WHERE event_id=? AND revision=?", id, rev).Scan(&body); err != nil {
		return e, err
	}
	err := json.Unmarshal(body, &e)
	return e, err
}

const (
	maxScanItems = 10000
	maxScanBytes = 256 << 20
)

// ScanSources reads one keyset batch. MaxBytes bounds the stored event-body bytes read per call:
// a header pass selects candidates with their body length, and bodies are loaded and decoded one
// at a time only while the running total stays within MaxBytes. An event whose body alone exceeds
// MaxBytes is Oversized and its body is never loaded.
func (s *Store) ScanSources(ctx context.Context, auth model.Auth, space string, cur model.SourceCursor, lim model.ScanLimits) (model.SourceBatch, error) {
	return s.scanSources(ctx, auth, space, cur, lim, nil)
}

func (s *Store) scanSources(ctx context.Context, auth model.Auth, space string, cur model.SourceCursor, lim model.ScanLimits, since *int64) (model.SourceBatch, error) {
	var b model.SourceBatch
	if lim.MaxItems <= 0 || lim.MaxItems > maxScanItems || lim.MaxBytes <= 0 || lim.MaxBytes > maxScanBytes {
		return b, fmt.Errorf("scan limits out of range: %w", model.ErrInvalid)
	}
	defer s.lockPrimary(ctx)()
	if err := s.readAuth(ctx, auth, space, ""); err != nil {
		return b, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return b, err
	}
	defer tx.Rollback()
	b.CorpusWatermark, b.ControlWatermark, err = readWatermarks(ctx, tx)
	if err != nil {
		return b, err
	}
	from, key, seq := "events e", "e.id", "0"
	args := []any{cur.AfterEventID}
	if since != nil {
		// Page by journal sequence so a mature journal does not walk all previously
		// changed event IDs for a one-event update. Manifest ranges order their spans at seal time.
		from = "(SELECT event_id,seq FROM evidence_changes WHERE space_id=?) ch CROSS JOIN events e ON e.id=ch.event_id"
		key, seq = "ch.seq", "ch.seq"
		args = []any{space, max(*since, cur.AfterChange)}
	}
	args = append(args, space, lim.MaxItems+1)
	rows, err := tx.QueryContext(ctx, `SELECT e.id,e.current_revision,length(CAST(r.body AS BLOB)),c.id,`+seq+` FROM `+from+`
 JOIN conversations c ON c.id=e.conversation_id
 JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
 WHERE `+key+`>? AND e.deleted=0 AND c.deleted=0 AND c.space_id=?
 AND NOT EXISTS(SELECT 1 FROM tombstones t WHERE t.kind='event' AND t.id=e.id)
 ORDER BY `+key+` LIMIT ?`, args...)
	if err != nil {
		return b, err
	}
	type head struct {
		id, conv    string
		rev, n, seq int64
	}
	var heads []head
	for rows.Next() {
		var h head
		if err := rows.Scan(&h.id, &h.rev, &h.n, &h.conv, &h.seq); err != nil {
			rows.Close()
			return b, err
		}
		heads = append(heads, h)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return b, err
	}
	var total int64
	more := false
	for i, h := range heads {
		if i >= lim.MaxItems {
			more = true
			break
		}
		if err := s.authorize(ctx, auth, space, policy.SourceRead, h.id); err != nil {
			return model.SourceBatch{}, err
		}
		item := model.SourcePart{Ref: model.EventRef{EventID: h.id, Revision: h.rev}, ConversationID: h.conv, SpaceID: space}
		if h.n > lim.MaxBytes {
			if len(b.Items) > 0 {
				more = true
				break
			}
			item.Oversized = true
		} else {
			if len(b.Items) > 0 && total+h.n > lim.MaxBytes {
				more = true
				break
			}
			total += h.n
			e, err := loadParts(ctx, tx, h.id, h.rev)
			if err != nil {
				return b, err
			}
			item.Ref.Parts = len(e.Parts)
			item.Parts = e.Parts
			item.Role = e.Role
		}
		b.Items = append(b.Items, item)
	}
	if more && len(b.Items) > 0 {
		last := heads[len(b.Items)-1]
		b.Next = &model.SourceCursor{AfterEventID: last.id, AfterChange: last.seq}
	}
	return b, nil
}

// validSupport checks one span against the current, visible source inside tx.
// It returns the exact span text. Errors: ErrNotFound (missing or other space),
// ErrDeleted, ErrConflict (stale revision), ErrInvalid (bad range).
func validSupport(ctx context.Context, q querier, space string, sp model.SpanRef) (string, error) {
	var c supportCache
	return c.text(ctx, q, space, sp)
}

// supportCache retains at most one source body within one PutDocuments transaction.
// It never caches authorization or survives the batch that loaded the source.
type supportCache struct {
	space, event string
	revision     int64
	parts        []model.Part
}

func (c *supportCache) text(ctx context.Context, q querier, space string, sp model.SpanRef) (string, error) {
	if err := sp.ValidateShape(); err != nil {
		return "", err
	}
	if c.space == space && c.event == sp.EventID && c.revision == sp.Revision {
		return sp.Extract(c.parts)
	}
	ev, err := loadEvent(ctx, q, sp.EventID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && ev.space != space) {
		return "", model.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if ev.deleted {
		return "", model.ErrDeleted
	}
	if sp.Revision != ev.current {
		return "", fmt.Errorf("span revision is not current: %w", model.ErrConflict)
	}
	e, err := loadParts(ctx, q, sp.EventID, sp.Revision)
	if err != nil {
		return "", err
	}
	c.space, c.event, c.revision, c.parts = space, sp.EventID, sp.Revision, e.Parts
	return sp.Extract(e.Parts)
}

func (s *Store) FilterCurrent(ctx context.Context, auth model.Auth, space string, spans []model.SpanRef) ([]bool, error) {
	out := make([]bool, len(spans))
	err := s.readerSnapshot(ctx, func(tx querier) error {
		if err := s.readAuth(ctx, auth, space, ""); err != nil {
			return err
		}
		allowed := map[string]bool{}
		for i, sp := range spans {
			ok, seen := allowed[sp.EventID]
			if !seen {
				switch err := s.authorize(ctx, auth, space, policy.SourceRead, sp.EventID); {
				case err == nil:
					ok = true
				case errors.Is(err, model.ErrDenied):
				default:
					return err
				}
				allowed[sp.EventID] = ok
			}
			if !ok {
				continue
			}
			_, err := validSupport(ctx, tx, space, sp)
			switch {
			case err == nil:
				out[i] = true
			case errors.Is(err, model.ErrNotFound), errors.Is(err, model.ErrDeleted), errors.Is(err, model.ErrConflict), errors.Is(err, model.ErrInvalid), errors.Is(err, sql.ErrNoRows):
			default:
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---- documents ----

func (s *Store) PutDocuments(ctx context.Context, auth model.Auth, space, gen string, docs []model.IndexDocument) error {
	defer s.lockPrimary(ctx)()
	if err := s.mutateAuth(ctx, auth, space, gen); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	m, err := loadGen(ctx, tx, space, gen)
	if err != nil {
		return err
	}
	if m.State != model.GenerationBuilding {
		return fmt.Errorf("generation is not building: %w", model.ErrConflict)
	}
	// Validate the target family for the whole batch before any write.
	for _, d := range docs {
		if err := d.Validate(); err != nil {
			return err
		}
		if beliefIndexKind(m.Kind) != (d.Memory != nil) {
			return fmt.Errorf("index document target differs from generation kind: %w", model.ErrInvalid)
		}
	}
	var prep string
	if m.Kind == model.GenerationVector {
		var ep model.EmbeddingProfile
		if err := loadProfile(ctx, tx, "embedding_profiles", m.EmbeddingProfileID, &ep); err != nil {
			return err
		}
		prep = ep.DocumentPrep
	}
	var support supportCache
	for _, d := range docs {
		if beliefIndexKind(m.Kind) {
			if err := s.putBeliefDocument(ctx, tx, auth, space, m, d); err != nil {
				return err
			}
			continue
		}
		for _, sp := range d.SourceSpans {
			if err := s.authorize(ctx, auth, space, policy.SourceRead, sp.EventID); err != nil {
				return err
			}
		}
		if err := putDocument(ctx, tx, space, m, d, &support, prep); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func putDocument(ctx context.Context, tx *sql.Tx, space string, m model.GenerationManifest, d model.IndexDocument, support *supportCache, prep string) error {
	if d.ID == "" || d.ID != model.IndexDocumentID(d) {
		return fmt.Errorf("document id missing or not content-addressed: %w", model.ErrInvalid)
	}
	if d.ProjectionProfileID != m.ProjectionProfileID {
		return fmt.Errorf("document projection differs from generation: %w", model.ErrInvalid)
	}
	if len(d.SourceSpans) != 1 {
		return fmt.Errorf("document needs exactly one source span: %w", model.ErrInvalid)
	}
	sp := d.SourceSpans[0]
	text, err := support.text(ctx, tx, space, sp)
	if err != nil {
		return err
	}
	if d.SourceSHA256 != hexSHA(text) || d.LexicalSHA256 != hexSHA(d.LexicalText) {
		return fmt.Errorf("document digest mismatch: %w", model.ErrInvalid)
	}
	var rowid int64
	var lt, ls, ss string
	err = tx.QueryRowContext(ctx, "SELECT rowid,lexical_text,lexical_sha256,source_sha256 FROM index_documents WHERE generation_id=? AND id=?", evidenceSlot(m.ID), d.ID).Scan(&rowid, &lt, &ls, &ss)
	if err == nil {
		if lt != d.LexicalText || ls != d.LexicalSHA256 || ss != d.SourceSHA256 {
			return model.ErrConflict
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM index_document_spans WHERE doc_rowid=? AND event_id=? AND revision=? AND part_index=? AND utf8_start=? AND utf8_end=?`,
			rowid, sp.EventID, sp.Revision, sp.PartIndex, sp.Start, sp.End).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			return model.ErrConflict
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var inputSHA any
	if m.Kind == model.GenerationVector {
		inputSHA = d.SourceSHA256
		if prep != "" {
			inputSHA = hexSHA(prep + text)
		}
	}
	res, err := tx.ExecContext(ctx, "INSERT INTO index_documents(id,generation_id,projection_profile_id,lexical_text,lexical_sha256,source_sha256,embedding_input_sha256) VALUES(?,?,?,?,?,?,?)",
		d.ID, evidenceSlot(m.ID), d.ProjectionProfileID, d.LexicalText, d.LexicalSHA256, d.SourceSHA256, inputSHA)
	if err != nil {
		return err
	}
	rowid, err = res.LastInsertId()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO index_document_spans(doc_rowid,event_id,revision,part_index,utf8_start,utf8_end) VALUES(?,?,?,?,?,?)",
		rowid, sp.EventID, sp.Revision, sp.PartIndex, sp.Start, sp.End); err != nil {
		return err
	}
	if !lexicalIndexKind(m.Kind) {
		return nil // vector generations are never queried lexically
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO "+ftsTable(m.ID)+"(rowid,lexical_text) VALUES(?,?)", rowid, d.LexicalText)
	return err
}

// ---- vectors ----

func (s *Store) PutVectors(ctx context.Context, auth model.Auth, space, gen string, docIDs []string, vecs [][]float32) error {
	if len(docIDs) != len(vecs) {
		return fmt.Errorf("document and vector counts differ: %w", model.ErrInvalid)
	}
	defer s.lockPrimary(ctx)()
	if err := s.mutateAuth(ctx, auth, space, gen); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	m, err := loadGen(ctx, tx, space, gen)
	if err != nil {
		return err
	}
	if m.State != model.GenerationBuilding || !vectorIndexKind(m.Kind) {
		return fmt.Errorf("generation does not accept vectors: %w", model.ErrConflict)
	}
	var ep model.EmbeddingProfile
	if err := loadProfile(ctx, tx, "embedding_profiles", m.EmbeddingProfileID, &ep); err != nil {
		return err
	}
	table := vecTable(gen)
	for i, id := range docIDs {
		v := vecs[i]
		if err := checkVector(ep, v); err != nil {
			return err
		}
		var rowid int64
		err := tx.QueryRowContext(ctx, "SELECT rowid FROM index_documents WHERE generation_id=? AND id=?", evidenceSlot(gen), id).Scan(&rowid)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("document not in generation (deleted or never put): %w", model.ErrNotFound)
		}
		if err != nil {
			return err
		}
		blob := encodeVec(v)
		var old []byte
		err = tx.QueryRowContext(ctx, "SELECT embedding FROM "+table+" WHERE doc_rowid=?", rowid).Scan(&old)
		if err == nil {
			if string(old) != string(blob) {
				return model.ErrConflict
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+"(doc_rowid,embedding) VALUES(?,?)", rowid, blob); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err == nil && m.Kind == model.GenerationVector && evidenceSlot(gen) != gen {
		s.recordVectorChanges(space, evidenceSlot(gen), docIDs)
	}
	return err
}

// checkVector validates dimensions, finiteness, zero vectors under cosine and unit norm.
func checkVector(ep model.EmbeddingProfile, v []float32) error {
	if len(v) != ep.Dimensions {
		return fmt.Errorf("vector has %d dimensions, profile has %d: %w", len(v), ep.Dimensions, model.ErrInvalid)
	}
	var sum float64
	for _, f := range v {
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return fmt.Errorf("vector is not finite: %w", model.ErrInvalid)
		}
		sum += float64(f) * float64(f)
	}
	if ep.Metric == "cosine" && sum == 0 {
		return fmt.Errorf("zero vector under cosine: %w", model.ErrInvalid)
	}
	if ep.Normalized && math.Abs(math.Sqrt(sum)-1) > 1e-3 {
		return fmt.Errorf("vector is not unit length: %w", model.ErrInvalid)
	}
	return nil
}

// ---- deletion purge ----

// purgeIndexForEvent also removes belief documents inheriting that source root.
func purgeIndexForEvent(ctx context.Context, tx *sql.Tx, id string) error {
	return purgeIndexRows(ctx, tx, `SELECT doc_rowid FROM index_document_spans WHERE event_id=?
 UNION SELECT doc_rowid FROM index_document_roots WHERE event_id=?`, id, id)
}

func purgeIndexForBelief(ctx context.Context, tx *sql.Tx, id string) error {
	return purgeIndexRows(ctx, tx, "SELECT doc_rowid FROM index_document_memory WHERE belief_id=?", id)
}

func purgeIndexRows(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	ids, err := scanValues[int64](ctx, tx, query, args...)
	if err != nil {
		return err
	}

	for _, id := range ids {
		var gen string
		var kind model.GenerationKind
		if err := tx.QueryRowContext(ctx, "SELECT d.generation_id,g.kind FROM index_documents d LEFT JOIN evidence_copies c ON c.slot=d.generation_id JOIN generations g ON g.id=coalesce(c.generation_id,d.generation_id) WHERE d.rowid=?", id).Scan(&gen, &kind); err != nil {
			return err
		}
		table := ftsTable(gen) + " WHERE rowid=?"
		if vectorIndexKind(kind) {
			table = vecTable(gen) + " WHERE doc_rowid=?"
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table, id); err != nil {
			return err
		}
		for _, table := range []string{"index_document_spans", "index_document_memory", "index_document_roots"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE doc_rowid=?", id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM index_documents WHERE rowid=?", id); err != nil {
			return err
		}
	}
	return nil
}
