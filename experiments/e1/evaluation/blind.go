package evaluation

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/harness"
	"github.com/YegorMy/minerva/model"
)

type GoldRef struct {
	EventID   string `json:"event_id"`
	Revision  int64  `json:"revision"`
	PartIndex int    `json:"part_index"`
	Start     int    `json:"utf8_start"`
	End       int    `json:"utf8_end"`
	Text      string `json:"text"`
}

func (r GoldRef) span() model.SpanRef {
	return model.SpanRef{EventID: r.EventID, Revision: r.Revision, PartIndex: r.PartIndex, Start: r.Start, End: r.End}
}

type GoldCase struct {
	ID                 string      `json:"id"`
	FamilyID           string      `json:"family_id"`
	SnapshotID         string      `json:"snapshot_id"`
	SourceLanguage     string      `json:"source_language"`
	Query              string      `json:"query"`
	ExpectedAbstention bool        `json:"expected_abstention"`
	RequiredClaims     []string    `json:"required_claims"`
	ProhibitedClaims   []string    `json:"prohibited_claims"`
	SupportGroups      [][]GoldRef `json:"support_groups"`
	Rubric             string      `json:"rubric"`
}
type GoldFile struct {
	Schema string     `json:"schema"`
	Cases  []GoldCase `json:"cases"`
}

type ReviewAnswer struct {
	Key                   harness.CaseKey `json:"key"`
	Status                string          `json:"status"` // accepted|error|unrun
	ErrorClass            string          `json:"error_class"`
	Answer                *harness.Answer `json:"answer"`
	ProtocolErrors        int             `json:"protocol_errors"`
	ProtocolErrorsByClass map[string]int  `json:"protocol_errors_by_class"`
}
type Quote struct {
	Ref  model.SpanRef `json:"ref"`
	Text string        `json:"text"`
}

// CitationContext is a common source window, not the exact cited span. Exact
// answer refs stay in the owner map and cannot be graded from this expanded view.
type CitationContext struct {
	EventID   string `json:"event_id"`
	Revision  int64  `json:"revision"`
	PartIndex int    `json:"part_index"`
	Text      string `json:"text"`
}
type BlindPacket struct {
	PacketID           string            `json:"packet_id"`
	Question           string            `json:"question"`
	ExpectedAbstention bool              `json:"expected_abstention"`
	RequiredClaims     []string          `json:"required_claims"`
	ProhibitedClaims   []string          `json:"prohibited_claims"`
	SupportGroups      [][]Quote         `json:"support_groups"`
	Rubric             string            `json:"rubric"`
	Answer             string            `json:"answer"`
	Abstained          bool              `json:"abstained"`
	CitationContexts   []CitationContext `json:"citation_contexts"`
}
type BlindMapRow struct {
	PacketID string       `json:"packet_id"`
	Result   ReviewAnswer `json:"result"`
}
type BlindMap struct {
	Schema        string        `json:"schema"`
	FreezeSHA256  string        `json:"freeze_sha256"`
	GoldSHA256    string        `json:"gold_sha256"`
	SeedSHA256    string        `json:"seed_sha256"`
	PacketsSHA256 string        `json:"packets_sha256"`
	Rows          []BlindMapRow `json:"rows"`
}
type BlindReport struct {
	Planned       int    `json:"planned"`
	Packets       int    `json:"packets"`
	Errors        int    `json:"errors"`
	Unrun         int    `json:"unrun"`
	PacketsSHA256 string `json:"packets_sha256"`
}

func loadGold(l *Loaded, path string) (map[string]GoldCase, error) {
	b, err := artifact.ReadFileLimited(path, 8<<20)
	if err != nil {
		return nil, err
	}
	if artifact.SHA256Hex(b) != l.Manifest.GoldSHA256 {
		return nil, invalid()
	}
	var f GoldFile
	if err = artifact.DecodeStrict(b, &f); err != nil {
		return nil, err
	}
	if f.Schema != "minerva-e1-gold-v1" || len(f.Cases) != len(l.Cases) {
		return nil, invalid()
	}
	out := map[string]GoldCase{}
	for _, g := range f.Cases {
		c, ok := l.Cases[g.ID]
		if !ok || out[g.ID].ID != "" || g.FamilyID != c.FamilyID || g.SnapshotID != c.SnapshotID || g.Query != c.Question || strings.TrimSpace(g.Rubric) == "" || len(g.ProhibitedClaims) == 0 {
			return nil, invalid()
		}
		if g.ExpectedAbstention {
			if len(g.RequiredClaims) != 0 || len(g.SupportGroups) != 0 {
				return nil, invalid()
			}
		} else if len(g.RequiredClaims) == 0 || len(g.SupportGroups) == 0 {
			return nil, invalid()
		}
		for _, group := range g.SupportGroups {
			if len(group) == 0 {
				return nil, invalid()
			}
			for _, r := range group {
				text, e := l.Snapshots[c.SnapshotID].SourceQuote(r.span(), c.ContextIDs)
				if e != nil || text != r.Text {
					return nil, invalid()
				}
			}
		}
		out[g.ID] = g
	}
	return out, nil
}

// WriteBlind is an evaluation-only gold boundary. It runs no model. The reviewer
// gets only review/, never owner-map.json, the secret seed, or the execution data.
// Every scheduled row remains in the owner map; only validated answers become
// human-rating packets. Format/style can still reveal clues about the arm.
func WriteBlind(l *Loaded, results []ReviewAnswer, goldPath, seedPath, outDir string) (BlindReport, error) {
	var report BlindReport
	gold, err := loadGold(l, goldPath)
	if err != nil {
		return report, err
	}
	seed, err := artifact.ReadFileLimited(seedPath, 32)
	if err != nil {
		return report, err
	}
	if len(seed) != 32 || artifact.SHA256Hex(seed) != l.Manifest.BlindSeed {
		return report, invalid()
	}
	if len(results) != len(l.Manifest.Schedule) {
		return report, invalid()
	}
	mapping := BlindMap{Schema: "e1-blind-map/1", FreezeSHA256: l.SHA256, GoldSHA256: l.Manifest.GoldSHA256, SeedSHA256: l.Manifest.BlindSeed, Rows: []BlindMapRow{}}
	packets := []BlindPacket{}
	for i, result := range results {
		if result.Key != l.Manifest.Schedule[i] {
			return report, invalid()
		}
		key, _ := artifact.Marshal(result.Key)
		mac := hmac.New(sha256.New, seed)
		mac.Write(key)
		pid := hex.EncodeToString(mac.Sum(nil))
		mapping.Rows = append(mapping.Rows, BlindMapRow{pid, result})
		report.Planned++
		switch result.Status {
		case "error":
			if result.Answer != nil {
				return report, invalid()
			}
			report.Errors++
			continue
		case "unrun":
			if result.Answer != nil {
				return report, invalid()
			}
			report.Unrun++
			continue
		case "accepted":
			if result.Answer == nil {
				return report, invalid()
			}
		default:
			return report, invalid()
		}
		c := l.Cases[result.Key.CaseID]
		g := gold[c.ID]
		a := result.Answer
		p := BlindPacket{PacketID: pid, Question: c.Question, ExpectedAbstention: g.ExpectedAbstention, RequiredClaims: g.RequiredClaims, ProhibitedClaims: g.ProhibitedClaims, Rubric: g.Rubric, Answer: a.Answer, Abstained: a.Abstained, SupportGroups: [][]Quote{}, CitationContexts: []CitationContext{}}
		for _, group := range g.SupportGroups {
			quotes := []Quote{}
			for _, r := range group {
				quotes = append(quotes, Quote{r.span(), r.Text})
			}
			p.SupportGroups = append(p.SupportGroups, quotes)
		}
		contexts := map[string]CitationContext{}
		for _, ref := range a.Citations {
			q, e := l.Snapshots[c.SnapshotID].SourceContext(ref, c.ContextIDs)
			if e != nil {
				return report, e
			}
			key, e := artifact.HashArray("e1-citation-context/1", ref.EventID, ref.Revision, ref.PartIndex)
			if e != nil {
				return report, e
			}
			contexts[key] = CitationContext{ref.EventID, ref.Revision, ref.PartIndex, q}
		}
		keys := make([]string, 0, len(contexts))
		for key := range contexts {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			p.CitationContexts = append(p.CitationContexts, contexts[key])
		}
		packets = append(packets, p)
	}
	sort.Slice(packets, func(i, j int) bool { return packets[i].PacketID < packets[j].PacketID })
	var raw []byte
	for _, p := range packets {
		b, e := artifact.JSONLine(p)
		if e != nil {
			return report, e
		}
		raw = append(raw, b...)
	}
	mapping.PacketsSHA256 = artifact.SHA256Hex(raw)
	report.Packets = len(packets)
	report.PacketsSHA256 = mapping.PacketsSHA256
	// Stage and fsync the complete release before publishing its directory.
	parent := filepath.Dir(outDir)
	unlock, err := lockedDir(parent)
	if err != nil {
		return report, err
	}
	defer unlock()
	if _, err = os.Lstat(outDir); !os.IsNotExist(err) {
		return report, invalid()
	}
	stage, err := os.MkdirTemp(parent, ".blind-stage-*")
	if err != nil {
		return report, err
	}
	defer os.RemoveAll(stage)
	if err = writeJSON(filepath.Join(stage, "owner-map.json"), mapping); err != nil {
		return report, err
	}
	if err = artifact.WriteFileSync(filepath.Join(stage, "review", "packets.jsonl"), raw); err != nil {
		return report, err
	}
	if err = artifact.WriteFileSync(filepath.Join(stage, "review", "RUBRIC.txt"), l.Rubric); err != nil {
		return report, err
	}
	if err = syncDir(filepath.Join(stage, "review")); err != nil {
		return report, err
	}
	if err = syncDir(stage); err != nil {
		return report, err
	}
	if err = os.Rename(stage, outDir); err != nil {
		return report, err
	}
	if err = syncDir(parent); err != nil {
		return report, err
	}
	return report, nil
}

type Rating struct {
	PacketID            string `json:"packet_id"`
	Status              string `json:"status"`
	Correct             *bool  `json:"correct"`
	CitationsSufficient *bool  `json:"citations_sufficient"`
	AttributionCorrect  *bool  `json:"attribution_correct"`
	StaleAnswer         *bool  `json:"stale_answer"`
	Reviewer            string `json:"reviewer"`
	Rationale           string `json:"rationale"`
}
type RatingsFile struct {
	Schema        string   `json:"schema"`
	PacketsSHA256 string   `json:"packets_sha256"`
	Rows          []Rating `json:"rows"`
}
type RatedRow struct {
	Key                   harness.CaseKey `json:"key"`
	FamilyID              string          `json:"family_id"`
	SourceLanguage        string          `json:"source_language"`
	ExpectedAbstention    bool            `json:"expected_abstention"`
	Rating                *Rating         `json:"rating"`
	ErrorClass            string          `json:"error_class"`
	ProtocolErrors        int             `json:"protocol_errors"`
	ProtocolErrorsByClass map[string]int  `json:"protocol_errors_by_class"`
}
type ScoreReport struct {
	Outcomes       harness.OutcomesReport `json:"outcomes"`
	Rows           []RatedRow             `json:"rows"`
	ProtocolErrors []ProtocolGroup        `json:"protocol_errors"`
}

type ProtocolGroup struct {
	Arm            string         `json:"arm"`
	ReplicateID    string         `json:"replicate_id"`
	Scheduled      int            `json:"scheduled"`
	RowsWithErrors int            `json:"rows_with_protocol_errors"`
	ErrorAttempts  int            `json:"protocol_error_attempts"`
	ByClass        map[string]int `json:"by_class"`
	RowFraction    float64        `json:"affected_rows_over_scheduled"`
}

// Score joins explicit human ratings by opaque packet ID. Missing ratings remain
// needs_review; execution errors stay in the denominator; duplicates and foreign
// packets are rejected. It performs no semantic inference from answer text.
func Score(l *Loaded, blindDir, goldPath, ratingsPath string) (ScoreReport, error) {
	var report ScoreReport
	gold, err := loadGold(l, goldPath)
	if err != nil {
		return report, err
	}
	var m BlindMap
	if err = readJSON(blindDir, "owner-map.json", &m); err != nil {
		return report, err
	}
	if m.Schema != "e1-blind-map/1" || m.FreezeSHA256 != l.SHA256 || m.GoldSHA256 != l.Manifest.GoldSHA256 || m.SeedSHA256 != l.Manifest.BlindSeed || len(m.Rows) != len(l.Manifest.Schedule) {
		return report, invalid()
	}
	packets, err := artifact.ReadInside(blindDir, "review/packets.jsonl", 64<<20)
	if err != nil {
		return report, err
	}
	if artifact.SHA256Hex(packets) != m.PacketsSHA256 {
		return report, invalid()
	}
	raw, err := artifact.ReadFileLimited(ratingsPath, 8<<20)
	if err != nil {
		return report, err
	}
	var rf RatingsFile
	if err = artifact.DecodeStrict(raw, &rf); err != nil {
		return report, err
	}
	if rf.Schema != "e1-blind-ratings/1" || rf.PacketsSHA256 != m.PacketsSHA256 {
		return report, invalid()
	}
	validPackets := map[string]bool{}
	seenPackets := map[string]bool{}
	for i, row := range m.Rows {
		if row.Result.Key != l.Manifest.Schedule[i] || !artifact.IsSHA256(row.PacketID) || seenPackets[row.PacketID] {
			return report, invalid()
		}
		seenPackets[row.PacketID] = true
		if row.Result.Status == "accepted" {
			validPackets[row.PacketID] = true
		}
	}
	ratings := map[string]Rating{}
	for _, r := range rf.Rows {
		if !validPackets[r.PacketID] || ratings[r.PacketID].PacketID != "" || strings.TrimSpace(r.Reviewer) == "" || strings.TrimSpace(r.Rationale) == "" || r.CitationsSufficient != nil {
			return report, invalid()
		}
		switch r.Status {
		case "scored":
			if r.Correct == nil {
				return report, invalid()
			}
		case "needs_review":
			if r.Correct != nil {
				return report, invalid()
			}
		default:
			return report, invalid()
		}
		ratings[r.PacketID] = r
	}
	var outcomes []harness.Outcome
	groups := map[[2]string]int{}
	for _, row := range m.Rows {
		r := row.Result
		gkey := [2]string{r.Key.Arm, r.Key.ReplicateID}
		idx, ok := groups[gkey]
		if !ok {
			idx = len(report.ProtocolErrors)
			groups[gkey] = idx
			report.ProtocolErrors = append(report.ProtocolErrors, ProtocolGroup{Arm: r.Key.Arm, ReplicateID: r.Key.ReplicateID, ByClass: map[string]int{}})
		}
		pg := &report.ProtocolErrors[idx]
		pg.Scheduled++
		if r.ProtocolErrors < 0 {
			return report, invalid()
		}
		n := 0
		for class, count := range r.ProtocolErrorsByClass {
			if class == "" || count < 0 {
				return report, invalid()
			}
			n += count
			pg.ByClass[class] += count
		}
		if n != r.ProtocolErrors {
			return report, invalid()
		}
		pg.ErrorAttempts += n
		if n > 0 {
			pg.RowsWithErrors++
		}
		c := l.Cases[r.Key.CaseID]
		g := gold[c.ID]
		o := harness.Outcome{CaseKey: r.Key}
		rated := RatedRow{Key: r.Key, FamilyID: c.FamilyID, SourceLanguage: g.SourceLanguage, ExpectedAbstention: g.ExpectedAbstention, ErrorClass: r.ErrorClass, ProtocolErrors: r.ProtocolErrors, ProtocolErrorsByClass: r.ProtocolErrorsByClass}
		switch r.Status {
		case "accepted":
			o.Status = "needs_review"
			if rate, ok := ratings[row.PacketID]; ok {
				o.Status = rate.Status
				o.Correct = rate.Correct
				rated.Rating = &rate
			}
		case "error":
			o.Status = "error"
		case "unrun":
			o.Status = "unrun"
		default:
			return report, invalid()
		}
		outcomes = append(outcomes, o)
		report.Rows = append(report.Rows, rated)
	}
	for i := range report.ProtocolErrors {
		g := &report.ProtocolErrors[i]
		g.RowFraction = float64(g.RowsWithErrors) / float64(g.Scheduled)
	}
	report.Outcomes, err = harness.CompleteOutcomes(l.Manifest.Schedule, outcomes)
	return report, err
}

// ValidateGold is an offline evaluation-only preflight. It checks committed gold
// and exact current source spans without creating packets or exposing their text.
// Retrieval and answer execution never call it.
func ValidateGold(l *Loaded, path string) error {
	_, err := loadGold(l, path)
	return err
}
