package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/model"
)

// Bounds of every file the reader opens.
const (
	maxFreeze = 8 << 20
	maxSuite  = 1 << 20
	maxScope  = 1 << 20
	maxAlias  = 1 << 20
	maxPool   = 32 << 20
)

var (
	idRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	categor = map[string]bool{"user_fact": true, "assistant_statement": true, "preference_application": true, "temporal": true, "update": true, "aggregation": true, "absent": true}
	answers = map[string]bool{"answerable": true, "absent_no_support": true, "absent_false_premise": true}
)

type freezeDoc struct {
	Schema string `json:"schema"`
	Inputs struct {
		SplitManifestSHA string `json:"split_manifest_sha256"`
		Splits           map[string]struct {
			ScopeFileSHA string `json:"scope_file_sha256"`
			Packs        map[string]struct {
				AliasMapSHA string `json:"alias_map_sha256"`
				SourceSHA   string `json:"source_md_sha256"`
			} `json:"packs"`
		} `json:"splits"`
	} `json:"inputs"`
	Splits map[string]struct {
		FinalC struct {
			AttemptID  string `json:"attempt_id"`
			SuiteSHA   string `json:"suite_sha256"`
			SuiteLines int    `json:"suite_lines"`
		} `json:"final_c"`
		Kept struct {
			Total int `json:"total"`
		} `json:"kept"`
		Chain      []chainEntry `json:"chain"`
		ADecisions *struct {
			Accept json.RawMessage `json:"accept"`
		} `json:"a_decisions"`
		Attempts json.RawMessage `json:"attempts"`
	} `json:"splits"`
}

type chainEntry struct {
	CaseID      string `json:"case_id"`
	Disposition string `json:"disposition"`
	Original    string `json:"original_candidate_sha256"`
	Fixed       string `json:"fixed_line_sha256"`
	Reverify    string `json:"reverify_verdict_line_sha256"`
}

type scopeDoc struct {
	Schema string `json:"schema"`
	Split  string `json:"split"`
	Packs  []struct {
		PackID      string `json:"pack_id"`
		AliasMapSHA string `json:"alias_map_sha256"`
		SourceSHA   string `json:"source_md_sha256"`
	} `json:"packs"`
}

type suiteLine struct {
	Schema, QID, CaseID, CandidateSHA, VerdictSHA, Category, Language, Answerability string
}

type suiteRaw struct {
	Schema          string `json:"schema"`
	QID             string `json:"qid"`
	CaseID          string `json:"case_id"`
	CandidateSHA    string `json:"candidate_sha256"`
	VerdictSHA      string `json:"verdict_sha256"`
	PrimaryCategory string `json:"primary_category"`
	Language        string `json:"language"`
	Answerability   string `json:"answerability"`
}

type candidate struct {
	Schema          string   `json:"schema"`
	CaseID          string   `json:"case_id"`
	Split           string   `json:"split"`
	ScopeSHA        string   `json:"scope_manifest_sha"`
	Query           string   `json:"query"`
	Language        string   `json:"language"`
	PrimaryCategory string   `json:"primary_category"`
	Answerability   string   `json:"answerability"`
	Required        []string `json:"required_claims"`
	Prohibited      []string `json:"prohibited_claims"`
	FixedFrom       string   `json:"fixed_from"`
}

type verdict struct {
	Schema       string `json:"schema"`
	CaseID       string `json:"case_id"`
	CandidateSHA string `json:"candidate_sha256"`
	Outcome      string `json:"outcome"`
	Groups       [][]struct {
		EventID    string `json:"event_id"`
		Revision   int64  `json:"revision"`
		PartIndex  int    `json:"part_index"`
		Start      int    `json:"utf8_start"`
		End        int    `json:"utf8_end"`
		PartSHA256 string `json:"part_sha256"`
	} `json:"resolved_support_groups"`
}

func bad(c ident.Code, where string) error { return ident.Fail(c, where) }

// OpenWith verifies the freeze, the A-fixed + accepted re-V chain, joins, uniqueness and the
// denominator before returning anything. Errors carry codes and file names only.
func OpenWith(ctx context.Context, root, split string, freezeSHA ident.SHA256, lay Layout) (*Loaded, error) {
	if !freezeSHA.Valid() {
		return nil, bad(ident.CodeHashMismatch, "freeze_sha")
	}
	raw, err := ident.ReadBounded(root, "DATA-FREEZE.json", maxFreeze)
	if err != nil {
		return nil, err
	}
	if ident.HashBytes(raw) != freezeSHA {
		return nil, bad(ident.CodeHashMismatch, "DATA-FREEZE.json")
	}
	var fz freezeDoc
	if err := ident.DecodeJSON(raw, &fz); err != nil || fz.Schema != "g3-data-freeze/1" {
		return nil, bad(ident.CodeStrictJSON, "DATA-FREEZE.json")
	}
	sp, ok := fz.Splits[split]
	in, ok2 := fz.Inputs.Splits[split]
	if !ok || !ok2 || !idRE.MatchString(split) {
		return nil, bad(ident.CodeSplitMismatch, "split")
	}
	scope, err := readScope(root, split, in.ScopeFileSHA, in.Packs, lay)
	if err != nil {
		return nil, err
	}
	if !idRE.MatchString(sp.FinalC.AttemptID) {
		return nil, bad(ident.CodePathEscape, "final_c.attempt_id")
	}
	suiteRel := lay.AttemptsDir + "/" + sp.FinalC.AttemptID + "/suite.jsonl"
	sb, err := ident.ReadBounded(root, suiteRel, maxSuite)
	if err != nil {
		return nil, err
	}
	if string(ident.HashBytes(sb)) != sp.FinalC.SuiteSHA {
		return nil, bad(ident.CodeHashMismatch, suiteRel)
	}
	lines, err := splitLines(sb, suiteRel)
	if err != nil {
		return nil, err
	}
	if len(lines) == 0 || len(lines) != sp.FinalC.SuiteLines || len(lines) != sp.Kept.Total {
		return nil, bad(ident.CodeDenominator, suiteRel)
	}
	items := make([]suiteRaw, len(lines))
	qids, cases := map[string]bool{}, map[string]bool{}
	for i, l := range lines {
		if err := ident.DecodeJSON(l, &items[i]); err != nil {
			return nil, bad(ident.CodeStrictJSON, suiteRel)
		}
		it := items[i]
		if it.Schema != "g3-suite-item/1" || it.QID == "" || it.CaseID == "" || !categor[it.PrimaryCategory] || !answers[it.Answerability] ||
			!ident.SHA256(it.CandidateSHA).Valid() || !ident.SHA256(it.VerdictSHA).Valid() {
			return nil, bad(ident.CodeStrictJSON, suiteRel)
		}
		if qids[it.QID] || cases[it.CaseID] {
			return nil, bad(ident.CodeDuplicateID, suiteRel)
		}
		qids[it.QID], cases[it.CaseID] = true, true
	}
	candPool, verdPool, err := readPools(root, lay)
	if err != nil {
		return nil, err
	}
	pinned, err := pinnedAccepts(sp.ADecisions)
	if err != nil {
		return nil, err
	}
	var arb map[string]string // case -> candidate sha of the sealed A accept decisions; read only for a positive pinned count
	if pinned > 0 {
		if arb, err = readArbiterAccepts(root, lay, sp.Attempts); err != nil {
			return nil, err
		}
		if len(arb) != pinned {
			return nil, bad(ident.CodeHashMismatch, "a_decisions.accept")
		}
	}
	matched := 0
	chain := map[string]chainEntry{}
	for _, c := range sp.Chain {
		if _, dup := chain[c.CaseID]; dup {
			return nil, bad(ident.CodeDuplicateID, "chain")
		}
		chain[c.CaseID] = c
	}
	l := &Loaded{gold: map[question.OpaqueID]Gold{}, scope: scope}
	cands := make([]candidate, len(items))
	vs := make([]verdict, len(items))
	for i, it := range items {
		cb, vb := candPool[it.CandidateSHA], verdPool[it.VerdictSHA]
		if cb == nil || vb == nil {
			return nil, bad(ident.CodeHashMismatch, "join "+it.QID)
		}
		var c candidate
		var v verdict
		if ident.DecodeJSON(cb, &c) != nil || ident.DecodeJSON(vb, &v) != nil || c.Schema != "g3-candidate/2" || v.Schema != "g3-verdict/1" {
			return nil, bad(ident.CodeStrictJSON, "join "+it.QID)
		}
		// An original candidate (not an A-fixed version, not a chain case) whose verifier verdict is
		// needs_review stays when the sealed arbiter accepted exactly this case and candidate.
		_, inChain := chain[it.CaseID]
		asha, hasArb := arb[it.CaseID]
		arbOK := hasArb && asha == it.CandidateSHA && c.FixedFrom == "" && !inChain
		vOK := v.Outcome == "accepted" || (v.Outcome == "needs_review" && arbOK)
		switch {
		case c.Split != split:
			return nil, bad(ident.CodeSplitMismatch, "candidate "+it.QID)
		case c.ScopeSHA != string(scope.ScopeSHA):
			return nil, bad(ident.CodeScopeMismatch, "candidate "+it.QID)
		case c.CaseID != it.CaseID || v.CaseID != it.CaseID || v.CandidateSHA != it.CandidateSHA || !vOK,
			c.PrimaryCategory != it.PrimaryCategory || c.Answerability != it.Answerability || c.Language != it.Language:
			return nil, bad(ident.CodeHashMismatch, "join "+it.QID)
		case strings.TrimSpace(c.Query) == "" || !utf8.ValidString(c.Query):
			return nil, bad(ident.CodeStrictJSON, "query "+it.QID)
		case len(c.Query) > question.MaxQueryBytes:
			return nil, bad(ident.CodeOversize, "query "+it.QID)
		}
		if arbOK {
			matched++
		}
		if ch, fixed := chain[it.CaseID]; fixed {
			if ch.Disposition != "fixed" || ch.Fixed != it.CandidateSHA || ch.Reverify != it.VerdictSHA || ch.Original != c.FixedFrom || c.FixedFrom == "" {
				return nil, bad(ident.CodeHashMismatch, "chain "+it.QID)
			}
			delete(chain, it.CaseID)
		} else if c.FixedFrom != "" {
			return nil, bad(ident.CodeHashMismatch, "chain "+it.QID) // an A-fixed version outside the chain
		}
		cands[i], vs[i] = c, v
	}
	for _, c := range chain {
		if c.Disposition == "fixed" {
			return nil, bad(ident.CodeHashMismatch, "chain entry without suite item")
		}
	}
	if matched != pinned {
		return nil, bad(ident.CodeHashMismatch, "arbiter accepts")
	}
	chainSHA, err := chainIdentity(sp.Chain)
	if err != nil {
		return nil, err
	}
	l.Pin = question.SuitePin{Split: split, DataFreezeSHA: freezeSHA, SuiteSHA: ident.SHA256(sp.FinalC.SuiteSHA), ChainSHA: chainSHA, ScopeSHA: scope.ScopeSHA, Denominator: len(items)}
	l.arbiter = matched
	return l.assign(items, cands, vs)
}

// assign gives every item a per-run OpaqueID by a pinned deterministic order that is unrelated
// to category or suite order, then builds the safe and private views.
func (l *Loaded) assign(items []suiteRaw, cands []candidate, vs []verdict) (*Loaded, error) {
	type keyed struct {
		i   int
		key ident.SHA256
	}
	ks := make([]keyed, len(items))
	for i, it := range items {
		k, err := ident.HashArray("g3-opaque/1", string(l.Pin.DataFreezeSHA), it.QID)
		if err != nil {
			return nil, err
		}
		ks[i] = keyed{i, k}
	}
	sort.Slice(ks, func(a, b int) bool { return ks[a].key < ks[b].key })
	l.m = PrivateMapping{QIDOf: map[question.OpaqueID]string{}, OpaqueOf: map[string]question.OpaqueID{}}
	l.items = make([]ItemRef, len(items))
	for i, it := range items {
		l.items[i] = ItemRef{QID: it.QID, CaseID: it.CaseID, CandidateSHA: ident.SHA256(it.CandidateSHA), VerdictSHA: ident.SHA256(it.VerdictSHA),
			PrimaryCategory: it.PrimaryCategory, Language: it.Language, Answerability: it.Answerability}
	}
	for n, k := range ks {
		id := question.OpaqueID(fmt.Sprintf("q%03d", n+1))
		it, c, v := items[k.i], cands[k.i], vs[k.i]
		l.qs = append(l.qs, question.Question{ID: id, Query: c.Query})
		l.m.QIDOf[id], l.m.OpaqueOf[it.QID] = it.QID, id
		g := Gold{ID: id, Answerability: it.Answerability, Required: append([]string{}, c.Required...), Prohibited: append([]string{}, c.Prohibited...)}
		for _, grp := range v.Groups {
			var spans []GoldSpan
			for _, s := range grp {
				spans = append(spans, GoldSpan{Ref: model.SpanRef{EventID: s.EventID, Revision: s.Revision, PartIndex: s.PartIndex, Start: s.Start, End: s.End, PartSHA256: s.PartSHA256}, PartSHA256: ident.SHA256(s.PartSHA256)})
			}
			g.SupportGroups = append(g.SupportGroups, spans)
		}
		l.gold[id] = g
	}
	return l, nil
}

func chainIdentity(ch []chainEntry) (ident.SHA256, error) {
	rows := make([]string, 0, len(ch))
	for _, c := range ch {
		h, err := ident.HashArray("g3-chain-row/1", c.CaseID, c.Disposition, c.Original, c.Fixed, c.Reverify)
		if err != nil {
			return "", err
		}
		rows = append(rows, string(h))
	}
	sort.Strings(rows)
	return ident.HashArray("g3-chain/1", rows...)
}

// aliasRef is one canonical part ref of a g3-alias-map/2 "aliases" entry. Every field is a pointer so
// that a missing member is an error and never a zero value that could collide as a canonical key.
type aliasRef struct {
	ConversationID *string `json:"conversation_id"`
	EventID        *string `json:"event_id"`
	Revision       *int64  `json:"revision"`
	PartIndex      *int    `json:"part_index"`
	PartSHA256     *string `json:"part_sha256"`
	UTF8Bytes      *int    `json:"utf8_bytes"`
}

type aliasDoc struct {
	PackID        string              `json:"pack_id"`
	Conversations map[string]string   `json:"conversations"`
	Aliases       map[string]aliasRef `json:"aliases"`
}

var aliasKeyRE = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]{0,127})/(c[0-9]+)\.m([0-9]{4,})\.p([0-9]+)$`)

const maxEventID = 256

type canonKey struct {
	event    string
	revision int64
	part     int
}

type canonVal struct {
	conversation, sha string
	bytes             int
}

// readScope reads the scope file of a split and returns the union of the canonical conversations of
// all its packs. A conversation may appear in several packs (disjoint slices under different local
// aliases) only when every such pack carries valid canonical refs of that conversation and the refs
// the packs share agree (conversation, part digest, length). Packs are a set: each freeze pack once.
func readScope(root, split, wantSHA string, packs map[string]struct {
	AliasMapSHA string `json:"alias_map_sha256"`
	SourceSHA   string `json:"source_md_sha256"`
}, lay Layout) (question.ScopeBinding, error) {
	sb, err := ident.ReadBounded(root, lay.ScopeFile, maxScope)
	if err != nil {
		return question.ScopeBinding{}, err
	}
	if string(ident.HashBytes(sb)) != wantSHA {
		return question.ScopeBinding{}, bad(ident.CodeScopeMismatch, lay.ScopeFile)
	}
	var sc scopeDoc
	if ident.DecodeJSON(sb, &sc) != nil || sc.Schema != "g3-scope/2" || len(sc.Packs) == 0 {
		return question.ScopeBinding{}, bad(ident.CodeStrictJSON, lay.ScopeFile)
	}
	if sc.Split != split {
		return question.ScopeBinding{}, bad(ident.CodeSplitMismatch, lay.ScopeFile)
	}
	out := question.ScopeBinding{Split: split, ScopeSHA: ident.SHA256(wantSHA)}
	union := map[string]bool{}
	usedPack := map[string]bool{}
	packsOf := map[string][]string{}         // canonical conversation -> packs listing it
	validRefs := map[string]map[string]int{} // pack -> conversation -> number of valid refs of it
	canon := map[canonKey]canonVal{}
	for _, p := range sc.Packs {
		if !idRE.MatchString(p.PackID) {
			return out, bad(ident.CodePathEscape, "pack id")
		}
		if usedPack[p.PackID] {
			return out, bad(ident.CodeDuplicateID, "pack "+p.PackID)
		}
		usedPack[p.PackID] = true
		if fp, ok := packs[p.PackID]; !ok || fp.AliasMapSHA != p.AliasMapSHA || fp.SourceSHA != p.SourceSHA {
			return out, bad(ident.CodeScopeMismatch, "pack "+p.PackID)
		}
		rel := lay.PacksDir + "/" + p.PackID + "/alias-map.json"
		ab, err := ident.ReadBounded(root, rel, maxAlias)
		if err != nil {
			return out, err
		}
		if string(ident.HashBytes(ab)) != p.AliasMapSHA {
			return out, bad(ident.CodeScopeMismatch, rel)
		}
		srel := lay.PacksDir + "/" + p.PackID + "/source.md"
		sb2, err := ident.ReadBounded(root, srel, maxPool)
		if err != nil {
			return out, err
		}
		if string(ident.HashBytes(sb2)) != p.SourceSHA {
			return out, bad(ident.CodeScopeMismatch, srel)
		}
		var am aliasDoc
		if ident.DecodeJSON(ab, &am) != nil || am.PackID != p.PackID {
			return out, bad(ident.CodeStrictJSON, rel)
		}
		inPack := map[string]bool{}
		for _, id := range am.Conversations {
			if id == "" || inPack[id] { // one conversation under two aliases of one alias-map
				return out, bad(ident.CodeDuplicateID, rel)
			}
			inPack[id] = true
			union[id] = true
			packsOf[id] = append(packsOf[id], p.PackID)
		}
		validRefs[p.PackID] = map[string]int{}
		inPackKeys := map[canonKey]bool{}
		for key, ref := range am.Aliases {
			m := aliasKeyRE.FindStringSubmatch(key)
			if m == nil || m[1] != p.PackID {
				return out, bad(ident.CodeScopeMismatch, rel+" alias")
			}
			conv, known := am.Conversations[m[2]]
			if !known {
				return out, bad(ident.CodeScopeMismatch, rel+" alias")
			}
			if ref.ConversationID == nil || ref.EventID == nil || ref.Revision == nil || ref.PartIndex == nil || ref.PartSHA256 == nil || ref.UTF8Bytes == nil {
				return out, bad(ident.CodeStrictJSON, rel+" ref")
			}
			if *ref.EventID == "" || len(*ref.EventID) > maxEventID || !utf8.ValidString(*ref.EventID) || *ref.Revision < 1 || *ref.PartIndex < 0 ||
				!ident.SHA256(*ref.PartSHA256).Valid() || *ref.UTF8Bytes < 0 {
				return out, bad(ident.CodeStrictJSON, rel+" ref")
			}
			if *ref.ConversationID != conv || fmt.Sprint(*ref.PartIndex) != m[4] {
				return out, bad(ident.CodeScopeMismatch, rel+" ref")
			}
			k := canonKey{*ref.EventID, *ref.Revision, *ref.PartIndex}
			if inPackKeys[k] {
				return out, bad(ident.CodeDuplicateID, rel+" ref")
			}
			inPackKeys[k] = true
			v := canonVal{conv, *ref.PartSHA256, *ref.UTF8Bytes}
			if have, seen := canon[k]; seen {
				switch {
				case have.conversation != v.conversation:
					return out, bad(ident.CodeScopeMismatch, "canonical ref bound to two conversations")
				case have.sha != v.sha || have.bytes != v.bytes:
					return out, bad(ident.CodeHashMismatch, "canonical ref with two contents")
				}
			} else {
				canon[k] = v
			}
			validRefs[p.PackID][conv]++
		}
	}
	// the packs are exactly the freeze packs, each once
	if len(usedPack) != len(packs) {
		return out, bad(ident.CodeScopeMismatch, "packs")
	}
	// a conversation listed by several packs needs valid refs of THAT conversation in every one of them
	for id, ps := range packsOf {
		if len(ps) < 2 {
			continue
		}
		for _, pk := range ps {
			if validRefs[pk][id] == 0 {
				return out, bad(ident.CodeScopeMismatch, "repeated conversation without refs in pack "+pk)
			}
		}
	}
	for id := range union {
		out.Conversations = append(out.Conversations, id)
	}
	sort.Strings(out.Conversations)
	return out, nil
}

// readPools indexes every candidate and verdict line under the attempts directory (plus the A-fixed candidate file) by its exact-byte sha.
func readPools(root string, lay Layout) (cands, verds map[string][]byte, err error) {
	cands, verds = map[string][]byte{}, map[string][]byte{}
	atts, err := ident.ListDir(root, lay.AttemptsDir)
	if err != nil {
		return nil, nil, err
	}
	for _, a := range atts {
		if !idRE.MatchString(a) {
			continue
		}
		names, err := ident.ListDir(root, lay.AttemptsDir+"/"+a)
		if err != nil {
			continue
		}
		for _, n := range names {
			var pool map[string][]byte
			switch n {
			case "candidates.jsonl":
				pool = cands
			case "verdicts.jsonl":
				pool = verds
			default:
				continue
			}
			rel := lay.AttemptsDir + "/" + a + "/" + n
			b, err := ident.ReadBounded(root, rel, maxPool)
			if err != nil {
				return nil, nil, err
			}
			ls, err := splitLines(b, rel)
			if err != nil {
				return nil, nil, err
			}
			for _, l := range ls {
				pool[string(ident.HashBytes(l))] = l
			}
		}
	}
	if lay.FixedCandidates != "" {
		b, err := ident.ReadBounded(root, lay.FixedCandidates, maxPool)
		if err != nil {
			return nil, nil, err
		}
		ls, err := splitLines(b, lay.FixedCandidates)
		if err != nil {
			return nil, nil, err
		}
		for _, l := range ls {
			cands[string(ident.HashBytes(l))] = l
		}
	}
	return cands, verds, nil
}

// splitLines requires LF-terminated, non-blank lines and returns them without the LF.
func splitLines(b []byte, where string) ([][]byte, error) {
	if len(b) == 0 {
		return nil, nil
	}
	if b[len(b)-1] != '\n' {
		return nil, bad(ident.CodeStrictJSON, where)
	}
	parts := bytes.Split(b[:len(b)-1], []byte("\n"))
	for _, p := range parts {
		if len(bytes.TrimSpace(p)) == 0 {
			return nil, bad(ident.CodeStrictJSON, where)
		}
	}
	return parts, nil
}
