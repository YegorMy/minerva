package suite

import (
	"encoding/json"
	"regexp"
	"strconv"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
)

// Sealed arbiter accept (RFC-014 M093/M094). A candidate kept because the arbiter (role A)
// decided "accept" although its original verifier verdict is needs_review. The authority is the
// verified freeze only: splits[split].attempts.list names the selected, completed, sealed-valid
// A attempts and pins each seal sha; the seal pins the sha of the decisions.jsonl bytes read here.
// Nothing is read for a split whose pinned a_decisions.accept is absent or 0.

const (
	maxSeal      = 1 << 20
	maxDecisions = 4 << 20
)

var countRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})$`)

type freezeAttempt struct {
	AttemptID string `json:"attempt_id"`
	Role      string `json:"role"`
	Outcome   string `json:"outcome"`
	SealSHA   string `json:"seal_sha256"`
	Selected  bool   `json:"selected"`
	SealedOK  *bool  `json:"sealed_validation_ok"`
}

type sealDoc struct {
	Schema    string            `json:"schema"`
	AttemptID string            `json:"attempt_id"`
	Outcome   string            `json:"outcome"`
	Files     map[string]string `json:"files"`
}

type decisionLine struct {
	Schema       string `json:"schema"`
	CaseID       string `json:"case_id"`
	CandidateSHA string `json:"candidate_sha256"`
	Outcome      string `json:"outcome"`
}

// pinnedAccepts is a_decisions.accept of the freeze split: 0 when absent, an error unless a
// non-negative integer.
func pinnedAccepts(raw *struct {
	Accept json.RawMessage `json:"accept"`
}) (int, error) {
	if raw == nil || raw.Accept == nil {
		return 0, nil
	}
	if !countRE.Match(raw.Accept) {
		return 0, bad(ident.CodeStrictJSON, "a_decisions.accept")
	}
	n, err := strconv.Atoi(string(raw.Accept))
	if err != nil {
		return 0, bad(ident.CodeStrictJSON, "a_decisions.accept")
	}
	return n, nil
}

// readArbiterAccepts returns case_id -> candidate sha of every unique accept decision of the
// selected sealed A attempts listed by the freeze.
func readArbiterAccepts(root string, lay Layout, rawList json.RawMessage) (map[string]string, error) {
	var att struct {
		List []freezeAttempt `json:"list"`
	}
	if rawList == nil || ident.DecodeJSON(rawList, &att) != nil {
		return nil, bad(ident.CodeStrictJSON, "attempts")
	}
	accepts, cases, seen := map[string]string{}, map[string]bool{}, map[string]bool{}
	selected := 0
	for _, a := range att.List {
		if a.Role != "A" || !a.Selected {
			continue
		}
		selected++
		if !idRE.MatchString(a.AttemptID) {
			return nil, bad(ident.CodePathEscape, "attempt id")
		}
		if seen[a.AttemptID] {
			return nil, bad(ident.CodeDuplicateID, "attempt "+a.AttemptID)
		}
		seen[a.AttemptID] = true
		if a.Outcome != "completed" || a.SealedOK == nil || !*a.SealedOK || !ident.SHA256(a.SealSHA).Valid() {
			return nil, bad(ident.CodeHashMismatch, "attempt "+a.AttemptID)
		}
		dir := lay.AttemptsDir + "/" + a.AttemptID
		sb, err := ident.ReadBounded(root, dir+"/seal.json", maxSeal)
		if err != nil {
			return nil, err
		}
		if string(ident.HashBytes(sb)) != a.SealSHA {
			return nil, bad(ident.CodeHashMismatch, dir+"/seal.json")
		}
		var seal sealDoc
		if ident.DecodeJSON(sb, &seal) != nil || seal.Schema != "g3-seal/1" || seal.AttemptID != a.AttemptID || seal.Outcome != "completed" {
			return nil, bad(ident.CodeStrictJSON, dir+"/seal.json")
		}
		want := seal.Files["decisions.jsonl"]
		db, err := ident.ReadBounded(root, dir+"/decisions.jsonl", maxDecisions)
		if err != nil {
			return nil, err
		}
		if !ident.SHA256(want).Valid() || string(ident.HashBytes(db)) != want {
			return nil, bad(ident.CodeHashMismatch, dir+"/decisions.jsonl")
		}
		lines, err := splitLines(db, dir+"/decisions.jsonl")
		if err != nil {
			return nil, err
		}
		for _, l := range lines {
			var d decisionLine
			if ident.DecodeJSON(l, &d) != nil || d.Schema != "g3-decision/1" || d.CaseID == "" || !ident.SHA256(d.CandidateSHA).Valid() ||
				(d.Outcome != "accept" && d.Outcome != "accept_fixed" && d.Outcome != "exclude") {
				return nil, bad(ident.CodeStrictJSON, dir+"/decisions.jsonl")
			}
			if cases[d.CaseID] {
				return nil, bad(ident.CodeDuplicateID, dir+"/decisions.jsonl")
			}
			cases[d.CaseID] = true
			if d.Outcome == "accept" {
				accepts[d.CaseID] = d.CandidateSHA
			}
		}
	}
	if selected == 0 {
		return nil, bad(ident.CodeHashMismatch, "no selected A attempt")
	}
	return accepts, nil
}
