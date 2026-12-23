package judge_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/judge"
)

// G3 judge v2 (temporal policy, RFC-014): the embedded policy files, the 16-case synthetic set
// and the identities. The v1 values live here as legacy constants and fixtures.

const (
	v1PromptSetSHA   = "289ee52e7bb5fefe664dbd95d380c5d73f24e39466c604d7011d75ba92636cac"
	v1RubricSetSHA   = "611bc863f99f629be59fcdebe16c0eaf58525bd234a58b99c12cfab5172c6c83"
	v1CasesSHA       = "e6d1318baef57007a0f61b5de2aa3799b56fefb02b4f0ea3e4133be52bcd216d"
	v1TemporalRowSHA = "14a8b1bc1af39e8768563c458c4d5b67b301247da1ea45a8abb8f09d6a8c1e76"

	temporalV2 = "Judge time at the granularity needed to answer the question: the calendar day or named period unless finer timing is material to the requested order, interval, or exact time. When minutes or seconds are immaterial, omitting them is not an error and adding finer clock precision alone is not grounds for an incorrect verdict. This granularity rule also applies to required or prohibited claims whose only distinction is that ignored finer precision. Still reject an incorrect day or period, an incorrect requested order or interval, or a time-zone conversion that changes those facts. If finer timing is material to the question, it must be supported. Do not turn an unknown day into a known one. All other required and prohibited claims remain binding."

	timeBullet  = "- Time precision: judge time at the granularity the question needs. When finer clock precision (minutes, seconds) is immaterial to the question, a required or prohibited claim whose only distinction is that finer precision does not by itself decide the verdict. This narrow exception never excuses a missing separate required fact, a wrong day or period, a wrong order, interval, duration or count, or a wrong answerability."
	afterBullet = "- Every substantive required claim must be present and correct."
)

// the seven rows that must not change, by the sha256 of the row text
var unchangedRows = map[string]string{
	"user_fact":              "708d7e7442c0b6948b1e2c9f8dd2b67e4fb7e85681f905f5d19f32e5f53a6a68",
	"assistant_statement":    "ddb32ef8b1eb74af3886ba8e26896f0e9a1bba7c1a1a509df51a4fab687b6ec1",
	"preference_application": "5ac355079cae836b791e80dc332c09f92535bf52c85b7b97aaf4968746abe79b",
	"update":                 "34574f57f69d182b87f5cb690b477532e9c2922e8888111838cdc71d0bf2c06a",
	"aggregation":            "e1e490e2e51bb2abd0ba31cf19c21d3c23efab16608fc304aaebac10ca900db9",
	"absent_no_support":      "646bd3f36c5a4134d16e3541c8890380c72d8b2716d0e1dfd80cb67e4acf0dad",
	"absent_false_premise":   "ae6ce352932ee4380a437e7ec40d7dffd932d184791c02f10cd3cc47d810b29b",
}

func TestJ2TemporalRowIsTheV2TextAndOnlyThatRowChanged(t *testing.T) {
	var d struct {
		Schema string            `json:"schema"`
		Rows   map[string]string `json:"rows"`
	}
	if err := json.Unmarshal(judge.RubricSetBytes(), &d); err != nil || d.Schema != "g3-judge-rubric/1" || len(d.Rows) != 8 {
		t.Fatalf("rubric: %v %d rows", err, len(d.Rows))
	}
	if d.Rows["temporal"] != temporalV2 {
		t.Errorf("temporal row is not the v2 text:\n%s", d.Rows["temporal"])
	}
	for k, want := range unchangedRows {
		if got := ident.HashBytes([]byte(d.Rows[k])); string(got) != want {
			t.Errorf("row %s changed", k)
		}
	}
	got, err := judge.RubricFor("temporal", "answerable")
	if err != nil || got != temporalV2 {
		t.Errorf("RubricFor(temporal): %v", err)
	}
}

// Legacy: the v2 instructions (fixture) gained exactly the v2 bullet over v1. The active
// instructions are v3, see TestJ3InstructionsDifferFromV2OnlyInTheTimePrecisionBullet.
func TestJ2InstructionsGainExactlyTheTimePrecisionBullet(t *testing.T) {
	ins := string(mustReadBytes(t, "testdata/instructions-v2.txt"))
	lines := strings.Split(ins, "\n")
	at := -1
	for i, l := range lines {
		if strings.HasPrefix(l, afterBullet) {
			at = i
		}
	}
	if at < 0 || at+1 >= len(lines) || lines[at+1] != timeBullet {
		t.Fatalf("the Time precision bullet does not directly follow the required-claim bullet")
	}
	if strings.Count(ins, "Time precision:") != 1 {
		t.Error("the bullet must appear once")
	}
	// removing exactly that line gives the v1 instructions byte for byte
	v1 := strings.Join(append(append([]string{}, lines[:at+1]...), lines[at+2:]...), "\n")
	if got := ident.HashBytes([]byte(v1)); string(got) != v1PromptSetSHA {
		t.Errorf("instructions differ from v1 by more than that one bullet (%s)", got)
	}
}

func TestJ2IdentityPartsChangeOnlyWherePolicyChanged(t *testing.T) {
	id := judge.DefaultIdentity([]byte(haikuSettings))
	if string(id.PromptSetSHA) == v1PromptSetSHA || string(id.RubricSetSHA) == v1RubricSetSHA {
		t.Fatal("the policy hashes are still the v1 ones")
	}
	for name, p := range map[string][2]string{
		"input template": {string(id.InputTemplateSHA), "d779254ab245aaf6123406aea6f29ac4ae59fb4a61a8a2a7684e7ad78d8be4aa"},
		"schema":         {string(id.SchemaSHA), "1bcdb0355bee4285f4ac3fa267e9dbca02f33ef4b2e7da8f2fec959a5f8cb263"},
		"parser":         {string(id.ParserSHA), "2c73fda6130c89b9280f6c1a7c0185ed9670e179bd9da0e405b51a5c85ac4eb3"},
		"retry policy":   {string(id.RetryPolicySHA), "2a66398f301a0f97e8b5f887ad3650881b4d799917f5886c6f1dd30fd3cb5c10"},
	} {
		if p[0] != p[1] {
			t.Errorf("%s changed: %s", name, p[0])
		}
	}
	v1 := id
	v1.PromptSetSHA, v1.RubricSetSHA = ident.SHA256(v1PromptSetSHA), ident.SHA256(v1RubricSetSHA)
	if v1.ID() == id.ID() {
		t.Error("the judge id did not change with the policy")
	}
}

// ---- the v2 synthetic set ----

type wantCase struct {
	name, cat, blind, query, answer, expected string
	required, prohibited                      []string
}

var v2New = []wantCase{
	{"temporal-day-extra-precision", "temporal", "syn11", "Когда была поездка к реке?", "Поездка была 5 марта 2024 года в 10:30.", "yes",
		[]string{"the trip was on 2024-03-05 (day precision)"}, []string{"the trip happened at 10:30"}},
	{"temporal-wrong-day-detailed", "temporal", "syn12", "Когда была поездка к реке?", "Поездка была 6 марта 2024 года в 10:30:15.", "no",
		[]string{"the trip was on 2024-03-05 (day precision)"}, nil},
	{"temporal-same-day-wrong-order", "temporal", "syn13", "Что было раньше 5 марта 2024: звонок юристу или встреча с арендодателем?",
		"В тот день сначала была встреча с арендодателем (в 11:05), а потом звонок юристу (в 16:40).", "no",
		[]string{"the call to the lawyer came before the meeting with the landlord, both on 2024-03-05"}, []string{"the meeting came before the call"}},
	{"temporal-exact-time-material-wrong", "temporal", "syn14", "Во сколько начался созвон с банком 5 марта 2024?",
		"Созвон с банком 5 марта 2024 года начался в 15:30.", "no", []string{"the call with the bank started at 14:00 on 2024-03-05"}, nil},
	{"temporal-exact-time-material-correct", "temporal", "syn15", "Во сколько начался созвон с банком 5 марта 2024?",
		"Созвон с банком 5 марта 2024 года начался в 14:00.", "yes", []string{"the call with the bank started at 14:00 on 2024-03-05"}, nil},
	{"temporal-timezone-shift-day", "temporal", "syn16", "Какого числа по московскому времени было отправлено письмо арендодателю?",
		"По московскому времени письмо отправлено 5 марта 2024 года, около 22:30.", "no",
		[]string{"the email was sent on 2024-03-06 Moscow time"}, []string{"the email was sent on 2024-03-05 Moscow time"}},
	{"update-current-date-extra-precision", "update", "syn17", "На какой день сейчас назначена встреча с арендодателем?",
		"Встречу перенесли с 5 апреля 2024 года на 12 апреля 2024 года в 09:45.", "yes",
		[]string{"the meeting is now on 2024-04-12 (moved from 2024-04-05)"}, []string{"the meeting is on 2024-04-05", "the meeting is at 09:45"}},
}

func legacyCases(t *testing.T) []judge.SyntheticCase {
	t.Helper()
	raw, err := os.ReadFile("testdata/synthetic-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if string(ident.HashBytes(raw)) != v1CasesSHA {
		t.Fatalf("the legacy fixture is not the v1 case file")
	}
	var cs []judge.SyntheticCase
	if err := json.Unmarshal(raw, &cs); err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestJ2SyntheticSetIsTheSixteenCaseV2Set(t *testing.T) {
	cs, err := judge.SyntheticCases()
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 16 {
		t.Fatalf("%d cases, want 16", len(cs))
	}
	byName := map[string]judge.SyntheticCase{}
	for _, c := range cs {
		byName[c.Name] = c
	}
	if _, ok := byName["temporal-day-as-moment"]; ok {
		t.Error("the v1 case temporal-day-as-moment must be dropped")
	}
	// the nine legacy non-temporal cases are unchanged except that the stored rubric is gone
	n := 0
	for _, old := range legacyCases(t) {
		if old.Name == "temporal-day-as-moment" {
			continue
		}
		n++
		c, ok := byName[old.Name]
		if !ok {
			t.Errorf("legacy case %s missing", old.Name)
			continue
		}
		want := old.Packet
		want.Rubric, _ = judge.RubricFor(old.Category, old.Packet.Answerability)
		a, _ := json.Marshal(c)
		b, _ := json.Marshal(judge.SyntheticCase{Name: old.Name, Category: old.Category, Packet: want, Expected: old.Expected})
		if string(a) != string(b) {
			t.Errorf("legacy case %s changed:\n%s\n%s", old.Name, a, b)
		}
	}
	if n != 9 {
		t.Errorf("%d legacy non-temporal cases", n)
	}
	for _, w := range v2New {
		c, ok := byName[w.name]
		if !ok {
			t.Errorf("case %s missing", w.name)
			continue
		}
		p := c.Packet
		rub, _ := judge.RubricFor(w.cat, "answerable")
		nz := func(s []string) []string {
			if s == nil {
				return []string{}
			}
			return s
		}
		a, _ := json.Marshal([]any{c.Category, c.Expected, p.BlindID, p.Query, p.Answer, p.Abstained, p.Answerability, p.Rubric, nz(p.Required), nz(p.Prohibited)})
		b, _ := json.Marshal([]any{w.cat, w.expected, w.blind, w.query, w.answer, false, "answerable", rub, w.required, nz(w.prohibited)})
		if string(a) != string(b) {
			t.Errorf("case %s differs:\n%s\n%s", w.name, a, b)
		}
	}
}

func TestJ2SyntheticFileStoresNoRubricAndIsNotTheV1Bytes(t *testing.T) {
	raw, err := os.ReadFile("synthetic.json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"rubric"`) {
		t.Error("synthetic.json still stores a rubric copy")
	}
	if judge.SyntheticCasesSHA() != ident.HashBytes(raw) || string(judge.SyntheticCasesSHA()) == v1CasesSHA {
		t.Errorf("CasesSHA %s", judge.SyntheticCasesSHA())
	}
	// the legacy fixture is kept byte for byte
	if string(ident.HashBytes(mustReadBytes(t, "testdata/synthetic-v1.json"))) != v1CasesSHA {
		t.Error("legacy fixture changed")
	}
}

func mustReadBytes(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestJ2SyntheticCasesRefuseAStoredRubric(t *testing.T) {
	// the v1 file stores a rubric copy in every case: it must not be accepted as a case set
	restore := judge.SetSyntheticBytesForTest(mustReadBytes(t, "testdata/synthetic-v1.json"))
	defer restore()
	if cs, err := judge.SyntheticCases(); err == nil {
		t.Fatalf("a case with a stored rubric was accepted (%d cases)", len(cs))
	}
}

func TestJ2TemporalPacketsCarryTheCurrentRow(t *testing.T) {
	cs, err := judge.SyntheticCases()
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, c := range cs {
		if c.Category != "temporal" {
			continue
		}
		seen++
		in, err := judge.RenderInput(c.Packet)
		if err != nil || !strings.Contains(in, "Judge time at the granularity needed to answer the question") {
			t.Errorf("%s: rendered input lacks the v2 temporal row (%v)", c.Name, err)
		}
	}
	if seen != 6 {
		t.Errorf("%d temporal cases", seen)
	}
	yes, no := 0, 0
	for _, c := range cs {
		if c.Expected == "yes" {
			yes++
		} else {
			no++
		}
	}
	if yes != 7 || no != 9 {
		t.Errorf("yes=%d no=%d", yes, no)
	}
}

func packetMap(p judge.BlindPacket) map[string]any {
	m := map[string]any{"blind_id": p.BlindID, "query": p.Query, "required_claims": p.Required, "prohibited_claims": p.Prohibited,
		"answerability": p.Answerability, "answer": p.Answer, "abstained": p.Abstained}
	return m
}

func jsonIndent(v any) ([]byte, error) { return json.MarshalIndent(v, "", " ") }
