// Package suite reads the frozen G3 chain of one split and owns the private side of it:
// item references, gold and the OpaqueID mapping. Retrieval, answering and store code must
// not import this package (boundary R1, proven by a go list -deps test).
//
// On-disk layout consumed (relative to the G3 root; override with Layout):
//
//	DATA-FREEZE.json                         g3-data-freeze/1, sha pinned by the caller
//	private/attempts/<attempt>/candidates.jsonl, verdicts.jsonl   line pools (originals, re-V verdicts)
//	private/vars/V-<split>-rever-candidates.jsonl   A-fixed candidate lines (pooled by exact-byte sha;
//	                                         the chain pins each fixed line sha in DATA-FREEZE.json)
//	private/attempts/<final C>/suite.jsonl   g3-suite-item/1 lines
//	private/packs-v2/<split>-scope.json      g3-scope/2, sha == inputs.splits.<split>.scope_file_sha256
//	private/packs-v2/<pack>/{alias-map.json,source.md}   shas pinned by the scope file and the freeze;
//	                                         alias map conversations {cNN: id}
package suite

import (
	"context"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/model"
)

// ItemRef is the private reference of one suite item.
type ItemRef struct {
	QID, CaseID                              string
	CandidateSHA, VerdictSHA                 ident.SHA256
	PrimaryCategory, Language, Answerability string
}

// GoldSpan is one resolved support span.
type GoldSpan struct {
	Ref        model.SpanRef
	PartSHA256 ident.SHA256
}

// Gold is private: judge and report only.
type Gold struct {
	ID            question.OpaqueID
	Answerability string
	Required      []string
	Prohibited    []string
	SupportGroups [][]GoldSpan // OR of groups, AND inside; empty for no_support
	Rubric        string
}

// PrivateMapping links OpaqueID and QID; it belongs in the private directory only.
type PrivateMapping struct {
	QIDOf    map[question.OpaqueID]string
	OpaqueOf map[string]question.OpaqueID
}

// Layout locates the scope file, packs directory, attempts directory and the optional vars
// directory holding A-fixed candidate lines (all relative to the root).
type Layout struct{ ScopeFile, PacksDir, AttemptsDir, FixedCandidates string }

// DefaultLayout derives the conventional paths for a split.
func DefaultLayout(split string) Layout {
	return Layout{ScopeFile: "private/packs-v2/" + split + "-scope.json", PacksDir: "private/packs-v2",
		AttemptsDir: "private/attempts", FixedCandidates: "private/vars/V-" + split + "-rever-candidates.jsonl"}
}

// Loaded is a verified suite of one split.
type Loaded struct {
	Pin   question.SuitePin
	items []ItemRef
	qs    []question.Question
	gold  map[question.OpaqueID]Gold
	scope question.ScopeBinding
	m     PrivateMapping
	// arbiter is the number of sealed A accept decisions matched to kept suite items.
	arbiter int
}

func (l *Loaded) Questions() []question.Question { return append([]question.Question(nil), l.qs...) }
func (l *Loaded) Gold(id question.OpaqueID) (Gold, bool) {
	g, ok := l.gold[id]
	return g, ok
}

// Category is the primary category of an item; it feeds the judge rubric and O2 strata only.
func (l *Loaded) Category(id question.OpaqueID) (string, bool) {
	qid, ok := l.m.QIDOf[id]
	if !ok {
		return "", false
	}
	for _, it := range l.items {
		if it.QID == qid {
			return it.PrimaryCategory, true
		}
	}
	return "", false
}

// ArbiterAccepts is the number of sealed arbiter accept decisions matched to kept suite items.
func (l *Loaded) ArbiterAccepts() int { return l.arbiter }

func (l *Loaded) Items() []ItemRef                   { return append([]ItemRef(nil), l.items...) }
func (l *Loaded) Mapping() PrivateMapping            { return l.m }
func (l *Loaded) SourceScope() question.ScopeBinding { return l.scope }

// Open reads the chain with the default layout.
func Open(ctx context.Context, root, split string, freezeSHA ident.SHA256) (*Loaded, error) {
	return OpenWith(ctx, root, split, freezeSHA, DefaultLayout(split))
}

// FreezeSplitManifestSHA is inputs.split_manifest_sha256 of the data freeze whose own sha is freezeSHA.
func FreezeSplitManifestSHA(root string, freezeSHA ident.SHA256) (ident.SHA256, error) {
	if !freezeSHA.Valid() {
		return "", bad(ident.CodeHashMismatch, "freeze_sha")
	}
	raw, err := ident.ReadBounded(root, "DATA-FREEZE.json", maxFreeze)
	if err != nil {
		return "", err
	}
	if ident.HashBytes(raw) != freezeSHA {
		return "", bad(ident.CodeHashMismatch, "DATA-FREEZE.json")
	}
	var fz freezeDoc
	if err := ident.DecodeJSON(raw, &fz); err != nil || fz.Schema != "g3-data-freeze/1" {
		return "", bad(ident.CodeStrictJSON, "DATA-FREEZE.json")
	}
	if !ident.SHA256(fz.Inputs.SplitManifestSHA).Valid() {
		return "", bad(ident.CodeHashMismatch, "inputs.split_manifest_sha256")
	}
	return ident.SHA256(fz.Inputs.SplitManifestSHA), nil
}

// CheckAgainstSplitIDs requires the source scope of the split to equal ids exactly, as sets. A
// conversation of another split inside the packs, a missing one or an extra one is scope_mismatch.
func (l *Loaded) CheckAgainstSplitIDs(ids []string) error {
	want := map[string]bool{}
	for _, id := range ids {
		if id == "" || want[id] {
			return bad(ident.CodeScopeMismatch, "split ids")
		}
		want[id] = true
	}
	have := l.scope.Conversations
	if len(have) == 0 || len(have) != len(want) {
		return bad(ident.CodeScopeMismatch, "split ids")
	}
	for _, id := range have {
		if !want[id] {
			return bad(ident.CodeScopeMismatch, "split ids")
		}
	}
	return nil
}
