package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// An import writer uses either the regular store connection or the transaction
// that owns the complete sync pass.
type importWriter struct {
	store *Store
	q     querier
}

func (s *Store) CheckArtifacts(ctx context.Context, auth model.Auth, space string, artifacts []app.Artifact) error {
	defer s.lockPrimary(ctx)()
	if err := s.ready(); err != nil {
		return err
	}
	return (importWriter{s, s.db}).CheckArtifacts(ctx, auth, space, artifacts)
}

func (w importWriter) CheckArtifacts(ctx context.Context, auth model.Auth, space string, artifacts []app.Artifact) error {
	if err := w.store.authorize(ctx, auth, space, policy.SourceIngest, ""); err != nil {
		return err
	}
	for _, a := range artifacts {
		if a.SpaceID != space {
			return model.ErrDenied
		}
		var n int
		if err := w.q.QueryRowContext(ctx, "SELECT count(*) FROM tombstones WHERE kind='artifact' AND id=?", a.ID).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			return model.ErrDeleted
		}
	}
	return nil
}

func (s *Store) BeginImport(ctx context.Context, auth model.Auth, space, provider, origin, fingerprint string, artifacts []app.Artifact) (id string, err error) {
	err = s.txn(ctx, "begin_import", func(q querier) error {
		id, err = (importWriter{s, q}).BeginImport(ctx, auth, space, provider, origin, fingerprint, artifacts)
		if err != nil {
			return err
		}
		// A manual replay may change these heads independently of sync.
		_, err = q.ExecContext(ctx, "DELETE FROM sync_inputs WHERE space_id=? AND provider=? AND origin=?", space, provider, origin)
		return err
	})
	return id, err
}

func (w importWriter) BeginImport(ctx context.Context, auth model.Auth, space, provider, origin, fingerprint string, artifacts []app.Artifact) (string, error) {
	if err := w.store.authorize(ctx, auth, space, policy.SourceIngest, ""); err != nil {
		return "", err
	}
	for _, a := range artifacts {
		if a.SpaceID != space || a.ID == "" || a.Blob == "" {
			return "", model.ErrInvalid
		}
		var blocked int
		if err := w.q.QueryRowContext(ctx, "SELECT count(*) FROM tombstones WHERE kind='artifact' AND id=?", a.ID).Scan(&blocked); err != nil {
			return "", err
		}
		if blocked != 0 {
			return "", model.ErrDeleted
		}
		if _, err := w.q.ExecContext(ctx, "INSERT INTO artifacts(id,space_id,digest,size,blob) VALUES(?,?,?,?,?) ON CONFLICT(id) DO NOTHING", a.ID, space, a.Digest, a.Size, a.Blob); err != nil {
			return "", err
		}
	}
	id := app.NewID("run")
	if _, err := w.q.ExecContext(ctx, "INSERT INTO import_runs(id,space_id,provider,origin,fingerprint,status,recorded_at) VALUES(?,?,?,?,?,'running',?)", id, space, provider, origin, fingerprint, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return "", err
	}
	if err := audit(ctx, w.q, auth.Principal, "import.begin", id); err != nil {
		return "", err
	}
	return id, nil
}

// encodeEvent keeps raw JSON bytes separately: json.RawMessage marshaling can
// compact whitespace, which must never change the archived original bytes.
func encodeEvent(e model.Event) (body []byte, raw []byte, partRaw []byte, digest string, err error) {
	raw = append([]byte{}, e.Raw...)
	parts := append([]model.Part(nil), e.Parts...)
	originals := make([]string, len(parts))
	for i := range parts {
		originals[i] = string(parts[i].Raw)
		parts[i].Raw = nil
	}
	e.Raw = nil
	e.Parts = parts
	e.Revision = 0
	e.Ordinal = 0 // Source order belongs to each occurrence, not logical identity.
	e.RecordedAt = time.Time{}
	e.ArtifactID = ""
	e.Locator = ""
	b, err := json.Marshal(e)
	if err != nil {
		return nil, nil, nil, "", err
	}
	partRaw, err = json.Marshal(originals)
	if err != nil {
		return nil, nil, nil, "", err
	}
	h := sha256.New()
	h.Write(b)
	h.Write([]byte{0})
	h.Write(raw)
	h.Write([]byte{0})
	h.Write(partRaw)
	digest = hex.EncodeToString(h.Sum(nil))
	return b, raw, partRaw, digest, nil
}

func decodeEvent(body, raw, partRaw []byte, revision int64, artifact, locator string) (model.Event, error) {
	var e model.Event
	if err := json.Unmarshal(body, &e); err != nil {
		return e, err
	}
	var originals []string
	if err := json.Unmarshal(partRaw, &originals); err != nil {
		return e, err
	}
	if len(originals) != len(e.Parts) {
		return e, fmt.Errorf("corrupt part representation")
	}
	for i := range originals {
		e.Parts[i].Raw = json.RawMessage(originals[i])
	}
	e.Raw = raw
	e.Revision = revision
	e.ArtifactID = artifact
	e.Locator = locator
	return e, nil
}

func (s *Store) CommitBatch(ctx context.Context, auth model.Auth, run, space string, batch app.Batch) (r model.ImportReceipt, err error) {
	err = s.txn(ctx, "commit_import_batch", func(q querier) error {
		r, err = (importWriter{s, q}).CommitBatch(ctx, auth, run, space, batch)
		return err
	})
	return r, err
}

func (w importWriter) CommitBatch(ctx context.Context, auth model.Auth, run, space string, batch app.Batch) (model.ImportReceipt, error) {
	r := model.ImportReceipt{RunID: run, Status: "running"}
	if err := w.store.authorize(ctx, auth, space, policy.SourceIngest, run); err != nil {
		return r, err
	}
	tx := w.q
	var runSpace, status string
	if err := tx.QueryRowContext(ctx, "SELECT space_id,status,provider FROM import_runs WHERE id=?", run).Scan(&runSpace, &status, &r.Provider); err != nil {
		return r, err
	}
	if runSpace != space || status != "running" {
		return r, model.ErrInvalid
	}
	for _, c := range batch.Conversations {
		if c.SpaceID != space || c.ID == "" {
			return r, model.ErrInvalid
		}
		// active_leaf_event_id mirrors the provider's currently selected leaf: an
		// import that does not know it clears the column rather than keeping a stale value.
		if _, err := tx.ExecContext(ctx, `INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id,active_leaf_event_id) VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET title=excluded.title,parent_id=excluded.parent_id,
 active_leaf_event_id=excluded.active_leaf_event_id`, c.ID, c.SpaceID, c.Provider, c.Origin, c.ExternalID, c.Title, c.ParentID, c.ActiveLeafEventID); err != nil {
			return r, err
		}
		if err := ensureConversationContext(ctx, tx, c); err != nil {
			return r, err
		}
		// A record without a workspace keeps the stored one.
		if w := workspaceJSON(c.Workspace); w != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO conversation_workspace(conversation_id,workspace) VALUES(?,?)
 ON CONFLICT(conversation_id) DO UPDATE SET workspace=excluded.workspace`, c.ID, w); err != nil {
				return r, err
			}
		}
	}
	var alunaConversations map[string]struct{}
	if r.Provider == "aluna" && len(batch.Events) > 0 {
		alunaConversations = make(map[string]struct{})
	}
	var vocab *cardLexicon
	type areaTouch struct {
		past   bool     // a mark of the past was dropped or replaced
		events []string // events with a new mark
	}
	touched := map[string]*areaTouch{} // Aluna conversations whose area marks changed
	for _, e := range batch.Events {
		if alunaConversations != nil {
			alunaConversations[e.ConversationID] = struct{}{}
		}
		var eventSpace string
		if err := tx.QueryRowContext(ctx, "SELECT space_id FROM conversations WHERE id=? AND deleted=0", e.ConversationID).Scan(&eventSpace); err != nil {
			return r, err
		}
		if eventSpace != space || e.ID == "" || e.ExternalID == "" {
			return r, model.ErrInvalid
		}
		var artifactSpace string
		var deleted int
		if err := tx.QueryRowContext(ctx, "SELECT space_id,deleted FROM artifacts WHERE id=?", e.ArtifactID).Scan(&artifactSpace, &deleted); err != nil {
			return r, err
		}
		if artifactSpace != space {
			return r, model.ErrDenied
		}
		if deleted != 0 {
			return r, model.ErrDeleted
		}
		var blocked int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM tombstones WHERE kind='event' AND id=?", e.ID).Scan(&blocked); err != nil {
			return r, err
		}
		if blocked != 0 {
			return r, model.ErrDeleted
		}
		body, raw, partRaw, digest, err := encodeEvent(e)
		if err != nil {
			return r, err
		}
		var oldDigest string
		var previousBody []byte
		var current int64
		err = tx.QueryRowContext(ctx, `SELECT e.current_revision,r.digest,CASE WHEN r.digest<>? THEN r.body END
 FROM events e JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
 WHERE e.id=? AND e.deleted=0`, digest, e.ID).Scan(&current, &oldDigest, &previousBody)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return r, err
		}
		if err == nil && oldDigest == digest {
			r.Unchanged++
		} else {
			if current == 0 {
				r.Created++
				current = 1
			} else {
				r.Revised++
				current++
			}
			e.Revision = current
			e.RecordedAt = time.Now().UTC()
			var stored model.Event
			if err := json.Unmarshal(body, &stored); err != nil {
				return r, err
			}
			stored.RecordedAt = e.RecordedAt
			stored.Ordinal = e.Ordinal
			body, err = json.Marshal(stored)
			if err != nil {
				return r, err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO events(id,conversation_id,current_revision) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET current_revision=excluded.current_revision", e.ID, e.ConversationID, current); err != nil {
				return r, err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw) VALUES(?,?,?,?,?,?,?)", e.ID, current, e.ArtifactID, digest, string(body), raw, string(partRaw)); err != nil {
				return r, err
			}
			if humanCardEvent(e) {
				if vocab == nil {
					vocab, err = cardVocabulary(ctx, tx, space)
					if err != nil {
						return r, err
					}
				}
				if len(vocab.next) > 0 {
					if err := storeCardWords(ctx, tx, space, e, vocab.words(e)); err != nil {
						return r, err
					}
				}
			}
			if r.Provider == "aluna" {
				if err := indexCardJournal(ctx, tx, space, e); err != nil {
					return r, err
				}
				stored, replaced, err := storeJournalMark(ctx, tx, space, e, current)
				if err != nil {
					return r, err
				}
				if stored || replaced {
					t := touched[e.ConversationID]
					if t == nil {
						t = &areaTouch{}
						touched[e.ConversationID] = t
					}
					t.past = t.past || replaced
					t.events = append(t.events, e.ID)
				}
			}
			if err := indexEvent(ctx, tx, space, e, previousBody); err != nil {
				return r, err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO occurrences(event_id,revision,artifact_id,locator,ordinal) VALUES(?,?,?,?,?)", e.ID, current, e.ArtifactID, e.Locator, e.Ordinal); err != nil {
			return r, err
		}
	}
	// The order of the rows is known only now, after their occurrences. New rows after the settled
	// point go on from it; a change of the past folds the conversation again.
	for conversation, t := range touched {
		appended := false
		if !t.past {
			var err error
			if appended, err = appendsJournalAreas(ctx, tx, conversation, t.events); err != nil {
				return r, err
			}
		}
		fold := rebuildJournalAreas
		if appended {
			fold = continueJournalAreas
		}
		if err := fold(ctx, tx, conversation); err != nil {
			return r, err
		}
	}
	if err := reconcileTaskSources(ctx, tx, alunaConversations); err != nil {
		return r, err
	}
	if err := reconcileCardSources(ctx, tx, alunaConversations); err != nil {
		return r, err
	}
	if r.Created+r.Revised > 0 {
		if err := bumpWatermark(ctx, tx, "corpus"); err != nil {
			return r, err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE import_runs SET created=created+?,revised=revised+?,unchanged=unchanged+? WHERE id=?", r.Created, r.Revised, r.Unchanged, run); err != nil {
		return r, err
	}
	if err := audit(ctx, tx, auth.Principal, "import.batch", run); err != nil {
		return r, err
	}
	return r, nil
}

func (s *Store) FinishImport(ctx context.Context, auth model.Auth, run, space, status string, warnings int) error {
	defer s.lockPrimary(ctx)()
	if err := s.ready(); err != nil {
		return err
	}
	return (importWriter{s, s.db}).FinishImport(ctx, auth, run, space, status, warnings)
}

func (w importWriter) FinishImport(ctx context.Context, auth model.Auth, run, space, status string, warnings int) error {
	if err := w.store.authorize(ctx, auth, space, policy.SourceIngest, run); err != nil {
		return err
	}
	if status != "completed" && status != "failed" {
		return model.ErrInvalid
	}
	_, err := w.q.ExecContext(ctx, "UPDATE import_runs SET status=?,warnings=? WHERE id=? AND space_id=? AND status='running'", status, warnings, run, space)
	return err
}

func (s *Store) OpenEvent(ctx context.Context, auth model.Auth, ref model.SourceRef) (ev model.Event, err error) {
	err = s.readerSnapshot(ctx, func(c querier) error {
		var space string
		var deleted int
		var current int64
		err := c.QueryRowContext(ctx, "SELECT c.space_id,e.deleted,e.current_revision FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE e.id=?", ref.EventID).Scan(&space, &deleted, &current)
		if errors.Is(err, sql.ErrNoRows) {
			if !auth.Owner {
				return model.ErrDenied
			}
			return model.ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := s.authorize(ctx, auth, space, policy.SourceRead, ref.EventID); err != nil {
			return err
		}
		if deleted != 0 {
			return model.ErrDeleted
		}
		if ref.Revision == 0 {
			ref.Revision = current
		}
		if ref.Revision < 1 {
			return model.ErrInvalid
		}
		var body, raw, partRaw []byte
		var artifact string
		err = c.QueryRowContext(ctx, "SELECT body,raw,part_raw,artifact_id FROM event_revisions WHERE event_id=? AND revision=?", ref.EventID, ref.Revision).Scan(&body, &raw, &partRaw, &artifact)
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		if err != nil {
			return err
		}
		var locator string
		if err := c.QueryRowContext(ctx, "SELECT locator FROM occurrences WHERE event_id=? AND revision=? AND artifact_id=? ORDER BY locator LIMIT 1", ref.EventID, ref.Revision, artifact).Scan(&locator); err != nil {
			return err
		}
		ev, err = decodeEvent(body, raw, partRaw, ref.Revision, artifact, locator)
		return err
	})
	if err != nil {
		return model.Event{}, err
	}
	return ev, nil
}

func workspaceJSON(w *model.Workspace) string {
	if w == nil || w.CWD == "" {
		return ""
	}
	b, _ := json.Marshal(w)
	return string(b)
}

func parseWorkspace(s string) *model.Workspace {
	var w model.Workspace
	if s == "" || json.Unmarshal([]byte(s), &w) != nil || w.CWD == "" {
		return nil
	}
	return &w
}

// conversationWorkspace reads the stored workspace of one conversation; nil when unknown.
func conversationWorkspace(ctx context.Context, q querier, conversationID string) (*model.Workspace, error) {
	var s string
	err := q.QueryRowContext(ctx, "SELECT workspace FROM conversation_workspace WHERE conversation_id=?", conversationID).Scan(&s)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return parseWorkspace(s), nil
}
