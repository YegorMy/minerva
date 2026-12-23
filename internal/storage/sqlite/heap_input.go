package sqlite

import (
	"context"
	"database/sql"
	"encoding/binary"
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/YegorMy/minerva/model"
)

// Both tier search and the heap classify the current event from its canonical
// visible message parts. The trim set is Unicode White_Space, as in the evidence projector.
// This also works between an import and index publication.
const heapMessageSQL = `(
 ((r.body->>'$.role' IN ('user','assistant') AND r.body->>'$.kind' IN
   ('message','text','multimodal_text','audio_transcription','response_item',r.body->>'$.role'))
  OR (r.body->>'$.kind'='document' AND r.body->>'$.role' IN ('user','assistant','other')))
 AND EXISTS (SELECT 1 FROM json_each(r.body,'$.parts') hp
  WHERE hp.value->>'$.kind' IN ('text','audio_transcription')
  AND trim(hp.value->>'$.text',char(9,10,11,12,13,32,133,160,5760,8192,8193,8194,8195,8196,8197,8198,8199,8200,8201,8202,8232,8233,8239,8287,12288))!='')
)`

// HeapInput owns its matrix. No vector slot or SQLite read transaction stays
// pinned while the caller computes the hierarchy.
type HeapInput struct {
	Draft, VectorGeneration string
	Dimension               int
	Vectors                 []model.SourceRef
	Providers               []string
	Data                    []float32
	Short                   []model.SourceRef
}

func (s *Store) BeginHeapInput(ctx context.Context, auth model.Auth, space, algorithm string) (HeapInput, error) {
	var in HeapInput
	id, err := s.beginHeap(ctx, auth, space, "", algorithm, func(tx *sql.Tx, gen string) error {
		in.VectorGeneration = gen
		return readHeapInput(ctx, tx, space, &in)
	})
	if err != nil {
		return HeapInput{}, err
	}
	in.Draft = id
	return in, nil
}

func readHeapInput(ctx context.Context, tx *sql.Tx, space string, in *HeapInput) error {
	err := tx.QueryRowContext(ctx, `SELECT json_extract(p.spec,'$.dimensions') FROM embedding_profiles p
	 JOIN generations g ON g.embedding_profile_id=p.id WHERE g.id=? AND g.space_id=?`, in.VectorGeneration, space).Scan(&in.Dimension)
	if err != nil {
		return err
	}
	if in.Dimension <= 0 {
		return model.ErrInvalid
	}
	slot := evidenceSlot(in.VectorGeneration)
	// The C8 export first encounters conversations in document-ID order, then
	// sorts each conversation by source ordinal and event ID.
	rows, err := tx.QueryContext(ctx, `SELECT p.event_id,p.revision,c.id,c.provider,coalesce(json_extract(r.body,'$.ordinal'),0),d.lexical_text
	 FROM index_documents d JOIN index_document_spans p ON p.doc_rowid=d.rowid
	 JOIN events e ON e.id=p.event_id AND e.current_revision=p.revision AND e.deleted=0
	 JOIN conversations c ON c.id=e.conversation_id AND c.space_id=? AND c.deleted=0
	 JOIN event_revisions r ON r.event_id=p.event_id AND r.revision=p.revision
	 WHERE d.generation_id=? AND `+heapMessageSQL+` AND NOT EXISTS(SELECT 1 FROM tombstones WHERE kind='event' AND id=e.id)
	 AND NOT EXISTS(SELECT 1 FROM tombstones WHERE kind='conversation' AND id=c.id)
	 ORDER BY d.id,p.event_id`, space, slot)
	if err != nil {
		return err
	}
	defer rows.Close()
	type point struct {
		ref     model.SourceRef
		ordinal int64
		letters int
	}
	type group struct {
		provider string
		points   []*point
	}
	byRef := make(map[model.SourceRef]*point)
	byConv := make(map[string]*group)
	var groups []*group
	for rows.Next() {
		var ref model.SourceRef
		var conv, provider, txt string
		var ordinal int64
		if err := rows.Scan(&ref.EventID, &ref.Revision, &conv, &provider, &ordinal, &txt); err != nil {
			return err
		}
		p := byRef[ref]
		if p == nil {
			p = &point{ref: ref, ordinal: ordinal}
			byRef[ref] = p
			g := byConv[conv]
			if g == nil {
				g = &group{provider: provider}
				byConv[conv] = g
				groups = append(groups, g)
			}
			g.points = append(g.points, p)
		}
		// Python [^\W\d_] counts non-decimal Unicode numbers as well as letters.
		for _, r := range txt {
			if p.letters >= 40 {
				break
			}
			if unicode.IsLetter(r) || unicode.IsNumber(r) && !unicode.Is(unicode.Nd, r) {
				p.letters++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	output := make(map[model.SourceRef]int, len(byRef))
	for _, g := range groups {
		slices.SortFunc(g.points, func(a, b *point) int {
			if a.ordinal < b.ordinal {
				return -1
			}
			if a.ordinal > b.ordinal {
				return 1
			}
			return strings.Compare(a.ref.EventID, b.ref.EventID)
		})
		for _, p := range g.points {
			if p.letters < 40 {
				in.Short = append(in.Short, p.ref)
				continue
			}
			output[p.ref] = len(in.Vectors)
			in.Vectors = append(in.Vectors, p.ref)
			in.Providers = append(in.Providers, g.provider)
		}
	}
	if len(in.Vectors) > math.MaxInt/in.Dimension {
		return model.ErrInvalid
	}
	in.Data = make([]float32, len(in.Vectors)*in.Dimension)
	// The CTE sorts span keys, never the embeddings. Recycled slots may have
	// different rowids for identical chunks; sum in canonical span order.
	rows, err = tx.QueryContext(ctx, `WITH ordered AS MATERIALIZED (
	 SELECT p.event_id,p.revision,p.doc_rowid FROM index_documents d JOIN index_document_spans p ON p.doc_rowid=d.rowid
	 WHERE d.generation_id=? ORDER BY `+spanOrder+`)
	 SELECT o.event_id,o.revision,v.embedding FROM ordered o LEFT JOIN `+vecTable(in.VectorGeneration)+` v ON v.doc_rowid=o.doc_rowid`, slot)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ref model.SourceRef
		var raw sql.RawBytes
		if err := rows.Scan(&ref.EventID, &ref.Revision, &raw); err != nil {
			return err
		}
		i, ok := output[ref]
		if !ok {
			continue
		}
		if len(raw) != 4*in.Dimension {
			return model.ErrConflict
		}
		v := in.Data[i*in.Dimension : (i+1)*in.Dimension]
		for j := range v {
			v[j] += math.Float32frombits(binary.LittleEndian.Uint32(raw[4*j:]))
		}
	}
	return rows.Err()
}
