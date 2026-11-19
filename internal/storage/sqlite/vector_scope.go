package sqlite

import (
	"context"
	"encoding/binary"
	"math"

	"aluna/minerva/model"
)

func scopedDocuments(space, gen string, scope model.SourceScope, conversations []string) (string, []any) {
	where, args := sourceRestrictions(conversations, scope, "", "")
	args = append([]any{space}, args...)
	args = append(args, evidenceSlot(gen))
	// Source index documents have exactly one span. Start with the selected
	// conversations' events, then look up their chunks by the existing event index.
	return `WITH eligible_events AS MATERIALIZED (
 SELECT e.id FROM conversations c JOIN events e ON e.conversation_id=c.id
 LEFT JOIN conversation_workspace cw ON cw.conversation_id=c.id
 WHERE c.space_id=? AND c.deleted=0 AND e.deleted=0` + where + `)
 SELECT p.doc_rowid FROM eligible_events e
 CROSS JOIN index_document_spans p INDEXED BY index_document_spans_event ON p.event_id=e.id
 JOIN index_documents d ON d.rowid=p.doc_rowid
 WHERE d.generation_id=?`, args
}

func (s *Store) scopedVectorIDs(ctx context.Context, tx querier, space string, m model.GenerationManifest, ep model.EmbeddingProfile, query []float32, k int, scope model.SourceScope, conversations []string) ([]int64, error) {
	querySQL, args := scopedDocuments(space, m.ID, scope, conversations)
	order := "p.doc_rowid"
	if evidenceSlot(m.ID) != m.ID {
		order = spanOrder
	}
	rows, err := tx.QueryContext(ctx, querySQL+" ORDER BY "+order, args...)
	if err != nil {
		return nil, err
	}
	var ids []int64
	eligible := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			break
		}
		ids = append(ids, id)
		eligible[id] = true
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	if s.vectorRAM != nil {
		g := s.vectorRAM.slots[0]
		if g != nil && g.space == space && g.generation == m.ID && g.profile == ep.ID {
			return nearestRAM(ctx, g, ep, query, k, eligible)
		}
	}
	// Cold scoped queries load only these rows. This temporary subset must never
	// occupy the cache slot that promises a whole generation to global search.
	g := &ramGeneration{sourceOrdered: evidenceSlot(m.ID) != m.ID}
	for _, id := range ids {
		var raw []byte
		if err := tx.QueryRowContext(ctx, "SELECT embedding FROM "+vecTable(m.ID)+" WHERE doc_rowid=?", id).Scan(&raw); err != nil {
			return nil, err
		}
		if len(raw) != ep.Dimensions*4 {
			return nil, model.ErrInvalid
		}
		v := make([]float32, ep.Dimensions)
		for j := range v {
			v[j] = math.Float32frombits(binary.LittleEndian.Uint32(raw[j*4:]))
		}
		if err := checkVector(ep, v); err != nil {
			return nil, err
		}
		g.ids = append(g.ids, id)
		g.vectors = append(g.vectors, v...)
		g.norms = append(g.norms, cosineNorm(v))
	}
	return nearestRAM(ctx, g, ep, query, k, nil)
}
