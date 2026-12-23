// Package g3fx builds SYNTHETIC fixtures for G3 tests only: suite files that mimic the frozen
// schemas, and Minerva stores built from invented ChatGPT-shaped conversations. It must never
// be imported by production code and never touches private data.
package g3fx

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/model"
	rrfake "github.com/YegorMy/minerva/rerank/fake"
)

const Space = "g3"

type Msg struct {
	ID, Role, Text string
	Time           int64 // unix seconds; 0 = unknown
}

type Conv struct {
	Ext  string
	Msgs []Msg
}

// Source is an imported synthetic store (no embedder, no index).
type Source struct {
	Dir    string
	ConvID map[string]string         // external id -> minerva conversation id
	Event  map[string]model.EventRef // message id -> event ref
	Text   map[string]string
}

func exportJSON(convs []Conv) []byte {
	var out []any
	for _, c := range convs {
		mapping := map[string]any{"root": map[string]any{"id": "root", "message": nil, "parent": nil, "children": []string{c.Msgs[0].ID}}}
		parent := "root"
		for i, m := range c.Msgs {
			var kids []string
			if i+1 < len(c.Msgs) {
				kids = []string{c.Msgs[i+1].ID}
			}
			msg := map[string]any{"id": m.ID, "author": map[string]any{"role": m.Role}, "content": map[string]any{"content_type": "text", "parts": []string{m.Text}}}
			if m.Time != 0 {
				msg["create_time"] = m.Time
			}
			mapping[m.ID] = map[string]any{"id": m.ID, "message": msg, "parent": parent, "children": kids}
			parent = m.ID
		}
		out = append(out, map[string]any{"conversation_id": c.Ext, "title": "t", "current_node": c.Msgs[len(c.Msgs)-1].ID, "mapping": mapping})
	}
	b, _ := json.Marshal(out)
	return b
}

// NewSource imports convs into a fresh store directory. Ids are deterministic, so two sources
// built from the same convs share their logical source identity.
func NewSource(t testing.TB, convs []Conv) *Source {
	t.Helper()
	dir := t.TempDir()
	exp := filepath.Join(dir, "export")
	if err := os.Mkdir(exp, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"conversations.json": exportJSON(convs), "chat.html": []byte("<html>"), "user.json": []byte("{}")} {
		if err := os.WriteFile(filepath.Join(exp, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	data := filepath.Join(dir, "data")
	s, err := minerva.Open(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	auth := Owner()
	if _, err := s.ImportPath(ctx, auth, "chatgpt", "chatgpt-web", Space, exp); err != nil {
		t.Fatal(err)
	}
	src := &Source{Dir: data, ConvID: map[string]string{}, Event: map[string]model.EventRef{}, Text: map[string]string{}}
	for _, c := range convs {
		for _, m := range c.Msgs {
			er, err := s.LookupCurrent(ctx, auth, model.LookupKey{Provider: "chatgpt", Origin: "chatgpt-web", Space: Space, ConversationExternalID: c.Ext, EventExternalID: m.ID})
			if err != nil {
				t.Fatal(err)
			}
			ev, err := s.OpenSource(ctx, auth, model.SourceRef{EventID: er.EventID, Revision: er.Revision})
			if err != nil {
				t.Fatal(err)
			}
			src.ConvID[c.Ext] = ev.ConversationID
			src.Event[m.ID] = er
			src.Text[m.ID] = m.Text
		}
	}
	return src
}

func Owner() model.Auth { return model.Auth{Principal: "g3-owner", Owner: true, Writable: true} }

// Span is the whole-text span of message id.
func (s *Source) Span(id string) model.SpanRef {
	e := s.Event[id]
	return model.SpanRef{EventID: e.EventID, Revision: e.Revision, PartIndex: 0, Start: 0, End: len(s.Text[id])}
}

// Remember writes beliefs (a stand-in for fake extract/apply output) into the store.
func (s *Source) Remember(t testing.TB, ws ...model.BeliefWrite) []model.MemoryRef {
	t.Helper()
	ctx := context.Background()
	svc, err := minerva.Open(ctx, s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	var refs []model.MemoryRef
	for i, w := range ws {
		w.SpaceID = Space
		if w.RequestID == "" {
			w.RequestID = fmt.Sprintf("fx-%d", i)
		}
		r, err := svc.Remember(ctx, Owner(), w)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, r.Ref)
	}
	return refs
}

// Scope is the exact scope binding of the source's conversations.
func (s *Source) Scope(split string, scopeSHA ident.SHA256) question.ScopeBinding {
	b := question.ScopeBinding{Split: split, ScopeSHA: scopeSHA}
	for _, id := range s.ConvID {
		b.Conversations = append(b.Conversations, id)
	}
	sortStrings(b.Conversations)
	return b
}

func sortStrings(a []string) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}

// Binding builds a StoreBinding with the in-process fake embedder and reranker and the H1
// search profile (dense-rerank-v1, 50/0/50). snapshot is the caller-supplied pre-build hash.
func (s *Source) Binding(scope question.ScopeBinding) store.StoreBinding {
	em, rr := fake.New(), rrfake.New()
	return store.StoreBinding{
		StorePath: s.Dir, Auth: Owner(), SpaceID: Space, Scope: scope,
		SnapshotSHA: ident.HashBytes([]byte(s.Dir)),
		Embedding:   store.ProfilePin{ID: em.Profile().ID, SettingsSHA: ident.HashBytes([]byte("emb"))},
		Reranker:    store.ProfilePin{ID: rr.Profile().ID, SettingsSHA: ident.HashBytes([]byte("rr"))},
		Search: model.SearchProfile{EmbeddingProfileID: em.Profile().ID, RerankerProfileID: rr.Profile().ID,
			CandidatePolicy: model.CandidatePolicyDenseRerankV1, DenseTopK: 50, LexicalTopK: 0, MaxPairs: 50},
		Embedder: em, Rerank: rr,
	}
}

// DemoConvs are two invented conversations (the cal scope).
func DemoConvs() []Conv {
	return []Conv{
		{Ext: "conv-a", Msgs: []Msg{
			{ID: "m1", Role: "user", Text: "я люблю зелёный чай по утрам", Time: 1700000000},
			{ID: "m2", Role: "assistant", Text: "совет про зимородок на реке: смотри рано утром", Time: 1700000100},
		}},
		{Ext: "conv-b", Msgs: []Msg{
			{ID: "m3", Role: "user", Text: "мой редактор vim с тёмной темой", Time: 1700001000},
			{ID: "m4", Role: "assistant", Text: "зимородок живёт у воды, редактор не нужен", Time: 1700001100},
		}},
	}
}

// ForeignConv is a source twin from another split: it must never enter a cal store.
func ForeignConv() Conv {
	return Conv{Ext: "conv-foreign", Msgs: []Msg{{ID: "m9", Role: "user", Text: "чужой разговор про зимородок из другого сплита", Time: 1700002000}}}
}

// Beliefs returns two invented beliefs over src's demo messages: one with a day-precision
// occurred_at and entity scope, one global with instant valid_from and an unknown-precision end.
func Beliefs(src *Source, tag string) []model.BeliefWrite {
	day := time.Date(2024, 3, 5, 0, 0, 0, 0, time.UTC)
	from := time.Date(2024, 1, 2, 10, 20, 30, 0, time.UTC)
	until := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	sp1, sp3 := src.Span("m1"), src.Span("m3")
	return []model.BeliefWrite{
		{Statement: tag + ": владелец любит зелёный чай", RecordKind: model.RecordPreference, Basis: model.BasisReported, Attribution: model.AttributionUser, Status: model.StatusActive,
			Scope: model.Scope{Entities: []string{"ent_secret_tea"}}, OccurredAt: &day, OccurredAtPrecision: model.PrecisionDay,
			Evidence: []model.EvidenceRef{{Span: &sp1}}},
		{Statement: tag + ": редактор vim с тёмной темой", RecordKind: model.RecordPreference, Basis: model.BasisReported, Attribution: model.AttributionUser, Status: model.StatusActive,
			Scope: model.Scope{Global: true}, ValidFrom: &from, ValidFromPrecision: model.PrecisionInstant, ValidUntil: &until,
			Evidence: []model.EvidenceRef{{Span: &sp3}}},
	}
}
