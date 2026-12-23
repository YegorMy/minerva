package g3fx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
)

// Sentinels are planted in every private-only field so tests can prove they never reach a
// retrieval request or the wire payload.
const (
	SentinelGold = "GOLD-SENTINEL-7c1"
	SentinelCase = "CASE-SENTINEL-7c1"
)

// Item is one synthetic suite entry.
type Item struct {
	Case          string
	Category      string
	Answerability string
	Query         string
	Required      []string
	Fixed         bool // A-fixed: the suite keeps the fixed version, re-verified by a second V
	// Support, when set, replaces the placeholder support groups of the verdict: OR of groups,
	// AND inside. Spans should point at real events of the synthetic store.
	Support [][]SupportSpan
	// VerdictOutcome is the outcome of the original verifier verdict; empty means "accepted".
	VerdictOutcome string
	// CandExtra overrides members of the original candidate line (for example "split" or "fixed_from").
	CandExtra map[string]any
}

// ArbDecision is one line of the synthetic arbiter decisions.jsonl. Case names an Item.Case; the
// zero values mean the well-formed default (the original candidate of that case, schema
// g3-decision/1).
type ArbDecision struct {
	Case         string
	Outcome      string
	CaseID       string // raw case_id override
	CandidateSHA string // raw candidate_sha256 override
	Schema       string // raw schema override
}

// ArbiterOpts writes a sealed selected completed A attempt and registers it in the freeze
// (attempts.list and a_decisions.accept = number of accept decisions). Hooks run before hashing,
// so they build a valid-but-different chain; Tamper afterwards breaks a pinned hash.
type ArbiterOpts struct {
	Attempt       string // default "A-1"
	Decisions     []ArbDecision
	EditDecisions func(lines [][]byte) [][]byte
	EditSeal      func(m map[string]any)
}

// SupportSpan is one resolved support span of a synthetic verdict.
type SupportSpan struct {
	EventID               string
	Revision              int64
	PartIndex, Start, End int
	PartSHA256            string // frozen full-part digest; empty = a synthetic placeholder
}

// SuiteOpts shapes the synthetic frozen chain. The Edit hooks run before hashing, so a hook can
// build a valid-but-different chain; Tamper hooks run after and break an existing hash.
type SuiteOpts struct {
	Split         string
	Items         []Item
	Conversations []string // scope conversations (store conversation ids) listed by the alias map

	// Packs, when non-empty, replaces Conversations and the single pack p1: every pack is written
	// (alias-map, source.md), listed by the scope file and by the freeze.
	Packs []PackOpts
	// ScopePackIDs, when set, is the pack list the scope file names (it may repeat or omit packs of
	// Packs), while the freeze still lists every pack of Packs: a scope/freeze pack-set mismatch.
	ScopePackIDs []string
	// SplitManifestSHA, when set, is written as inputs.split_manifest_sha256 of the freeze.
	SplitManifestSHA string

	// Arbiter, when set, adds a sealed A attempt (see ArbiterOpts).
	Arbiter *ArbiterOpts

	EditSuite  func(lines [][]byte) [][]byte
	EditFreeze func(m map[string]any)
	Tamper     map[string]func([]byte) []byte // relative path -> byte rewrite after writing
}

// PackOpts is one pack of a multi-pack scope.
type PackOpts struct {
	ID            string
	Conversations map[string]string // local alias "cNN" -> canonical conversation id
	// Refs, when non-nil, becomes the alias-map "aliases" member: key "<ID>/cNN.mMMMM.pK" -> raw
	// canonical ref object (see Ref). nil omits the member; an empty non-nil map writes {}.
	Refs map[string]map[string]any
}

// Ref builds a well-formed canonical ref object; a test deletes keys to make it malformed.
func Ref(conversation, event string, revision int64, part int, partSHA string, utf8Bytes int) map[string]any {
	return map[string]any{"conversation_id": conversation, "event_id": event, "revision": revision, "part_index": part,
		"part_sha256": partSHA, "utf8_bytes": utf8Bytes}
}

// PartSHA is the sha256 hex of a part text, for building refs.
func PartSHA(text string) string { return sha([]byte(text)) }

// WriteSplitManifest writes a split manifest ({"families":[{"split","conversation_ids"}]}) and
// returns its path and sha256.
func WriteSplitManifest(t testing.TB, bySplit map[string][]string) (string, string) {
	t.Helper()
	var fams []any
	var names []string
	for s := range bySplit {
		names = append(names, s)
	}
	sort.Strings(names)
	for _, s := range names {
		fams = append(fams, map[string]any{"split": s, "conversation_ids": bySplit[s]})
	}
	b := line(map[string]any{"families": fams})
	p := filepath.Join(t.TempDir(), "split-manifest.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p, sha(b)
}

// Suite is a written synthetic chain.
type Suite struct {
	Root      string
	Split     string
	FreezeSHA ident.SHA256
	ScopeSHA  ident.SHA256
	QIDs      []string
	Queries   map[string]string // case -> query
}

func line(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func sha(b []byte) string { return string(ident.HashBytes(b)) }

func write(t testing.TB, root, rel string, data []byte) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func jsonl(lines [][]byte) []byte {
	var buf bytes.Buffer
	for _, l := range lines {
		buf.Write(l)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// DefaultItems is a small cal-like suite: seven answerable and absent items, one A-fixed.
func DefaultItems() []Item {
	return []Item{
		{Case: "c-01", Category: "user_fact", Answerability: "answerable", Query: "Какой чай любит владелец?", Required: []string{SentinelGold + " required"}},
		{Case: "c-02", Category: "assistant_statement", Answerability: "answerable", Query: "Что советовал ассистент про зимородка?", Required: []string{"advice"}},
		{Case: "c-03", Category: "update", Answerability: "answerable", Query: "Какой у владельца сейчас редактор?", Required: []string{"editor"}, Fixed: true},
		{Case: "c-04", Category: "temporal", Answerability: "answerable", Query: "Когда была поездка к реке?", Required: []string{"date"}},
		{Case: "c-05", Category: "absent", Answerability: "absent_no_support", Query: "Какой марки велосипед у владельца?"},
		{Case: "c-06", Category: "absent", Answerability: "absent_false_premise", Query: "Почему владелец продал дом?", Required: []string{"never sold"}},
	}
}

// WriteSuite writes a synthetic frozen chain (g3-data-freeze/1, g3-candidate/2,
// g3-verdict/1, g3-suite-item/1, g3-scope/2, alias map) under a fresh temp root.
func WriteSuite(t testing.TB, o SuiteOpts) Suite {
	t.Helper()
	if o.Split == "" {
		o.Split = "cal"
	}
	if o.Items == nil {
		o.Items = DefaultItems()
	}
	root := t.TempDir()
	// alias map and scope
	conv := map[string]string{}
	for i, id := range o.Conversations {
		conv[fmt.Sprintf("c%02d", i+1)] = id
	}
	am := line(map[string]any{"pack_id": "p1", "conversations": conv})
	write(t, root, "private/packs-v2/p1/alias-map.json", am)
	write(t, root, "private/packs-v2/p1/source.md", []byte("source"))
	scopePacks := []any{map[string]any{"pack_id": "p1", "source_md_sha256": sha([]byte("source")), "alias_map_sha256": sha(am)}}
	freezePacks := map[string]any{"p1": map[string]any{"alias_map_sha256": sha(am), "source_md_sha256": sha([]byte("source"))}}
	if len(o.Packs) > 0 {
		scopePacks, freezePacks = nil, map[string]any{}
		for _, p := range o.Packs {
			doc := map[string]any{"schema": "g3-alias-map/2", "pack_id": p.ID, "conversations": p.Conversations}
			if p.Refs != nil {
				doc["aliases"] = p.Refs
			}
			pam := line(doc)
			src := []byte("source-" + p.ID)
			write(t, root, "private/packs-v2/"+p.ID+"/alias-map.json", pam)
			write(t, root, "private/packs-v2/"+p.ID+"/source.md", src)
			scopePacks = append(scopePacks, map[string]any{"pack_id": p.ID, "source_md_sha256": sha(src), "alias_map_sha256": sha(pam)})
			freezePacks[p.ID] = map[string]any{"alias_map_sha256": sha(pam), "source_md_sha256": sha(src)}
		}
	}
	if len(o.ScopePackIDs) > 0 {
		byID := map[string]any{}
		for _, sp := range scopePacks {
			byID[sp.(map[string]any)["pack_id"].(string)] = sp
		}
		scopePacks = nil
		for _, id := range o.ScopePackIDs {
			scopePacks = append(scopePacks, byID[id])
		}
	}
	scope := line(map[string]any{"schema": "g3-scope/2", "split": o.Split, "packs": scopePacks})
	write(t, root, "private/packs-v2/"+o.Split+"-scope.json", scope)
	scopeSHA := sha(scope)

	var origCands, verds, fixCands, reVerds [][]byte
	var suiteItems []map[string]any
	origSHA := map[string]string{} // case -> original candidate sha
	var chain []any
	sorted := append([]Item(nil), o.Items...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Category != sorted[j].Category {
			return sorted[i].Category < sorted[j].Category
		}
		return sorted[i].Case < sorted[j].Case
	})
	for n, it := range sorted {
		cand := func(extra map[string]any) []byte {
			m := map[string]any{"schema": "g3-candidate/2", "case_id": it.Case + "-" + SentinelCase, "split": o.Split, "scope_manifest_sha": scopeSHA,
				"author": map[string]any{"role": "G", "task": "t", "attempt_id": "G-1"}, "families": []string{"p1/c01"},
				"query": it.Query, "language": "ru", "primary_category": it.Category, "tags": []string{},
				"answerability": it.Answerability, "required_claims": nz(it.Required), "prohibited_claims": []string{SentinelGold + " prohibited"},
				"support_groups": []any{}, "absence_rationale": "", "scope_checked": "pack", "uncertain": false, "generation_notes": ""}
			for k, v := range extra {
				m[k] = v
			}
			return line(m)
		}
		caseID := it.Case + "-" + SentinelCase
		orig := cand(it.CandExtra)
		origCands = append(origCands, orig)
		groups := []any{[]any{map[string]any{"alias": "p1/c01.m0001.p0", "event_id": "evt_x", "revision": 1, "part_index": 0, "utf8_start": 0, "utf8_end": 4, "part_sha256": sha([]byte("p")), "quote_sha256": sha([]byte("q"))}}}
		if it.Support != nil {
			groups = []any{}
			for _, grp := range it.Support {
				var spans []any
				for _, sp := range grp {
					ps := sp.PartSHA256
					if ps == "" {
						ps = sha([]byte("p"))
					}
					spans = append(spans, map[string]any{"alias": "p1/c01.m0001.p0", "event_id": sp.EventID, "revision": sp.Revision, "part_index": sp.PartIndex, "utf8_start": sp.Start, "utf8_end": sp.End, "part_sha256": ps, "quote_sha256": sha([]byte("q"))})
				}
				groups = append(groups, spans)
			}
		}
		ver := func(candSHA string, outcome string) []byte {
			return line(map[string]any{"schema": "g3-verdict/1", "case_id": caseID, "candidate_sha256": candSHA, "outcome": outcome, "reason": "ok", "explanation": "",
				"resolved_support_groups": groups,
				"canonical_families":      []string{"conv"}, "verifier_attempt_id": "V-1"})
		}
		candSHA, verSHA := sha(orig), ""
		origSHA[it.Case] = candSHA
		vo := it.VerdictOutcome
		if vo == "" {
			vo = "accepted"
		}
		v := ver(candSHA, vo)
		verds = append(verds, v)
		verSHA = sha(v)
		if it.Fixed {
			fixed := cand(map[string]any{"fixed_from": candSHA, "required_claims": []string{"fixed " + SentinelGold}})
			fixCands = append(fixCands, fixed)
			rv := ver(sha(fixed), "accepted")
			reVerds = append(reVerds, rv)
			chain = append(chain, map[string]any{"case_id": caseID, "disposition": "fixed", "original_candidate_sha256": candSHA, "fixed_line_sha256": sha(fixed), "reverify_verdict_line_sha256": sha(rv)})
			candSHA, verSHA = sha(fixed), sha(rv)
		}
		suiteItems = append(suiteItems, map[string]any{"schema": "g3-suite-item/1", "qid": fmt.Sprintf("%s-Q-%03d", o.Split, n+1), "case_id": caseID,
			"candidate_sha256": candSHA, "verdict_sha256": verSHA, "primary_category": it.Category, "language": "ru", "answerability": it.Answerability})
	}
	var suiteLines [][]byte
	var qids []string
	queries := map[string]string{}
	for i, m := range suiteItems {
		suiteLines = append(suiteLines, line(m))
		qids = append(qids, m["qid"].(string))
		queries[sorted[i].Case] = sorted[i].Query
	}
	if o.EditSuite != nil {
		suiteLines = o.EditSuite(suiteLines)
	}
	suite := jsonl(suiteLines)
	write(t, root, "private/attempts/G-1/candidates.jsonl", jsonl(origCands))
	write(t, root, "private/attempts/V-1/verdicts.jsonl", jsonl(verds))
	if len(fixCands) > 0 {
		write(t, root, "private/vars/V-"+o.Split+"-rever-candidates.jsonl", jsonl(fixCands))
		write(t, root, "private/attempts/V-2/verdicts.jsonl", jsonl(reVerds))
	}
	write(t, root, "private/attempts/C-fin/suite.jsonl", suite)

	freeze := map[string]any{"schema": "g3-data-freeze/1",
		"inputs": map[string]any{"splits": map[string]any{o.Split: map[string]any{"scope_file_sha256": scopeSHA,
			"packs": freezePacks}}},
		"splits": map[string]any{o.Split: map[string]any{
			"final_c": map[string]any{"attempt_id": "C-fin", "suite_sha256": sha(suite), "suite_lines": len(suiteLines)},
			"kept":    map[string]any{"total": len(suiteLines)},
			"chain":   chain}}}
	if o.Arbiter != nil {
		a := o.Arbiter
		aid := a.Attempt
		if aid == "" {
			aid = "A-1"
		}
		var dl [][]byte
		accepts := 0
		for _, d := range a.Decisions {
			m := map[string]any{"schema": "g3-decision/1", "case_id": d.Case + "-" + SentinelCase, "candidate_sha256": origSHA[d.Case],
				"outcome": d.Outcome, "reason": "r", "explanation": ""}
			if d.CaseID != "" {
				m["case_id"] = d.CaseID
			}
			if d.CandidateSHA != "" {
				m["candidate_sha256"] = d.CandidateSHA
			}
			if d.Schema != "" {
				m["schema"] = d.Schema
			}
			if d.Outcome == "accept" {
				accepts++
			}
			dl = append(dl, line(m))
		}
		if a.EditDecisions != nil {
			dl = a.EditDecisions(dl)
		}
		db := jsonl(dl)
		write(t, root, "private/attempts/"+aid+"/decisions.jsonl", db)
		seal := map[string]any{"schema": "g3-seal/1", "attempt_id": aid, "outcome": "completed", "tokens": "unknown", "sealed": "t",
			"files": map[string]any{"decisions.jsonl": sha(db)}}
		if a.EditSeal != nil {
			a.EditSeal(seal)
		}
		sb := line(seal)
		write(t, root, "private/attempts/"+aid+"/seal.json", sb)
		sp := freeze["splits"].(map[string]any)[o.Split].(map[string]any)
		sp["a_decisions"] = map[string]any{"accept": accepts}
		sp["attempts"] = map[string]any{"list": []any{map[string]any{"attempt_id": aid, "role": "A", "task": "arbiter", "outcome": "completed",
			"tokens": "unknown", "seal_sha256": sha(sb), "selected": true, "sealed_validation_ok": true}}}
	}
	if o.SplitManifestSHA != "" {
		freeze["inputs"].(map[string]any)["split_manifest_sha256"] = o.SplitManifestSHA
	}
	if o.EditFreeze != nil {
		o.EditFreeze(freeze)
	}
	fb := line(freeze)
	write(t, root, "DATA-FREEZE.json", fb)
	for rel, f := range o.Tamper {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		write(t, root, rel, f(b))
	}
	return Suite{Root: root, Split: o.Split, FreezeSHA: ident.HashBytes(fb), ScopeSHA: ident.SHA256(scopeSHA), QIDs: qids, Queries: queries}
}

func nz(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
