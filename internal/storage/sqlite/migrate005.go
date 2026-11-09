package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"aluna/minerva/migrations"
	"aluna/minerva/model"
)

// migrationFault lets tests inject a failure at a named stage of the 004 to 005 upgrade.
var migrationFault func(stage string) error

func fault(stage string) error {
	if migrationFault != nil {
		return migrationFault(stage)
	}
	return nil
}

const legacyPage = 100

// legacyBeliefBody recodes a v4 memory body (model.Memory JSON) as a canonical Belief body.
// A quarantined or otherwise unreadable-on-purpose body stays the erased body "{}".
func legacyBeliefBody(m model.Memory) model.Belief {
	b := model.Belief{
		ID: m.ID, SpaceID: m.SpaceID, Revision: m.Revision, Statement: m.Statement,
		RecordKind: m.Kind, Attribution: model.AttributionUnknown, Basis: model.BasisUnclassified,
		Status: m.Status, RecordedAt: m.RecordedAt, Author: m.Author, Reason: m.Reason, Legacy: true,
	}
	for _, r := range m.Refs {
		r := r
		b.Evidence = append(b.Evidence, model.EvidenceRef{Event: &r})
	}
	return b
}

// beliefToMemory projects a legacy-shaped Belief back to the v4 Memory value.
func beliefToMemory(b model.Belief) model.Memory {
	m := model.Memory{ID: b.ID, SpaceID: b.SpaceID, Revision: b.Revision, Kind: b.RecordKind, Status: b.Status,
		Statement: b.Statement, Author: b.Author, Reason: b.Reason, RecordedAt: b.RecordedAt}
	for _, e := range b.Evidence {
		switch {
		case e.Event != nil:
			m.Refs = append(m.Refs, *e.Event)
		case e.Span != nil:
			m.Refs = append(m.Refs, model.SourceRef{EventID: e.Span.EventID, Revision: e.Span.Revision})
		}
	}
	return m
}

type legacyRow struct {
	item, body, space string
	rev               int64
	quarantined       bool
}

// transferLegacyMemory moves memory_* and write_requests into the belief tables inside tx and
// drops the old tables. Any error leaves the caller to roll the whole upgrade back.
func transferLegacyMemory(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO beliefs(id,space_id,current_revision,quarantined,legacy)
 SELECT id,space_id,current_revision,quarantined,1 FROM memory_items`); err != nil {
		return err
	}
	lastItem, lastRev := "", int64(0)
	for {
		rows, err := tx.QueryContext(ctx, `SELECT r.item_id,r.revision,r.body,i.space_id,i.quarantined FROM memory_revisions r
 JOIN memory_items i ON i.id=r.item_id WHERE (r.item_id>? OR (r.item_id=? AND r.revision>?)) ORDER BY r.item_id,r.revision LIMIT ?`,
			lastItem, lastItem, lastRev, legacyPage)
		if err != nil {
			return err
		}
		var page []legacyRow
		for rows.Next() {
			var r legacyRow
			var q int
			if err = rows.Scan(&r.item, &r.rev, &r.body, &r.space, &q); err != nil {
				rows.Close()
				return err
			}
			r.quarantined = q != 0
			page = append(page, r)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(page) == 0 {
			break
		}
		for _, r := range page {
			if err := transferRevision(ctx, tx, r); err != nil {
				return fmt.Errorf("legacy memory %s@%d: %w", r.item, r.rev, err)
			}
		}
		last := page[len(page)-1]
		lastItem, lastRev = last.item, last.rev
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO belief_evidence(belief_id,revision,ord,event_id,event_revision)
 SELECT item_id,item_revision,
  row_number() OVER (PARTITION BY item_id,item_revision ORDER BY event_id,event_revision)-1,event_id,event_revision
 FROM memory_refs`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO request_receipts(principal,request_id,digest,scheme,kind,receipt)
 SELECT principal,request_id,digest,?,'belief',json_object('belief_id',item_id,'revision',revision) FROM write_requests`, model.DigestLegacyMemoryV1); err != nil {
		return err
	}
	if err := fault("before_drop"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, migrations.DropLegacyMemory); err != nil {
		return err
	}
	return fault("after_drop")
}

func transferRevision(ctx context.Context, tx *sql.Tx, r legacyRow) error {
	body, status, kind, author, recorded := "{}", "", "", "", ""
	if !r.quarantined {
		var m model.Memory
		if err := json.Unmarshal([]byte(r.body), &m); err != nil {
			return err
		}
		bb, err := json.Marshal(legacyBeliefBody(m))
		if err != nil {
			return err
		}
		body, status, kind, author = string(bb), m.Status, m.Kind, m.Author
		recorded = m.RecordedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO belief_revisions(belief_id,revision,body,status,basis,record_kind,attribution,author,recorded_at)
 VALUES(?,?,?,?,?,?,?,?,?)`, r.item, r.rev, body, status, string(model.BasisUnclassified), kind, string(model.AttributionUnknown), author, recorded)
	return err
}
