package longmemeval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/extract"
	"github.com/YegorMy/minerva/experiments/e1/minervaexport"
	"github.com/YegorMy/minerva/experiments/e1/segment"
	"github.com/YegorMy/minerva/model"
)

// CaseOutput is everything one imported case contributes to the three sides.
type CaseOutput struct {
	Binding  CaseBinding
	Question QuestionRow
	Private  PrivateRow
	Segments int
}

// CasePaths are the public-root-relative locations of a case.
func casePaths(caseID string) (sources, export string) {
	return "cases/" + caseID + "/sources.json", "cases/" + caseID + "/export"
}

// ValidateItem checks everything the import relies on. Any failure is an explicit error: nothing
// is repaired, skipped or truncated.
func ValidateItem(it RawItem, allowEmpty bool) error {
	if err := it.Validate(); err != nil {
		return err
	}
	if k := jsonKind(it.Answer); k != "string" && k != "number" {
		return fmt.Errorf("question %q: answer is %s, want string or number", it.QuestionID, k)
	}
	if it.Question == "" || !utf8.ValidString(it.Question) {
		return fmt.Errorf("question %q: empty or invalid question text", it.QuestionID)
	}
	if _, err := ParseTime(it.QuestionDate, TimeBasisQuery); err != nil {
		return fmt.Errorf("question %q: question_date: %w", it.QuestionID, err)
	}
	if len(it.HaystackSessions) == 0 {
		return fmt.Errorf("question %q: empty haystack", it.QuestionID)
	}
	if _, _, err := SessionOrder(it.HaystackDates); err != nil {
		return fmt.Errorf("question %q: %w", it.QuestionID, err)
	}
	for si, s := range it.HaystackSessions {
		if len(s) == 0 {
			return fmt.Errorf("question %q session %d: empty session", it.QuestionID, si)
		}
		if it.HaystackSessionIDs[si] == "" {
			return fmt.Errorf("question %q session %d: empty session id", it.QuestionID, si)
		}
		nonEmpty := 0
		for ti, t := range s {
			if t.Role != "user" && t.Role != "assistant" {
				return fmt.Errorf("question %q session %d turn %d: unsupported role %q", it.QuestionID, si, ti, t.Role)
			}
			if t.Content == "" && !allowEmpty {
				return fmt.Errorf("question %q session %d turn %d: empty content (empty-turn policy is %q)", it.QuestionID, si, ti, EmptyTurnError)
			}
			if !utf8.ValidString(t.Content) {
				return fmt.Errorf("question %q session %d turn %d: invalid UTF-8", it.QuestionID, si, ti)
			}
			if t.Content != "" {
				nonEmpty++
			}
		}
		if nonEmpty == 0 {
			return fmt.Errorf("question %q session %d: no turn with content", it.QuestionID, si)
		}
	}
	return nil
}

func chatgptConversation(key string, turns []RawTurn, epoch int64) map[string]any {
	mapping := map[string]any{"root": map[string]any{"id": "root", "message": nil, "parent": nil, "children": []string{}}}
	parent, last := "root", ""
	for i, t := range turns {
		if t.Content == "" {
			continue // pinned empty-turn policy: kept in sources, omitted from the store
		}
		nid := fmt.Sprintf("n%04d", i)
		mapping[nid] = map[string]any{"id": nid, "parent": parent, "children": []string{}, "message": map[string]any{
			"id": TurnKey(i), "author": map[string]any{"role": t.Role}, "create_time": epoch,
			"content": map[string]any{"content_type": "text", "parts": []any{t.Content}}}}
		parent, last = nid, nid
	}
	return map[string]any{"conversation_id": key, "title": key, "current_node": last, "mapping": mapping}
}

// BuildCase imports one question into an isolated temporary Minerva store through the chatgpt
// adapter, builds its e1-export/1 into caseDir/export, writes caseDir/sources.json and performs
// the round-trip audit. caseDir must not exist. Any mismatch is an error and the caller discards
// caseDir.
func BuildCase(ctx context.Context, secret []byte, it RawItem, caseDir string, segBytes int, allowEmpty bool) (*CaseOutput, error) {
	if err := ValidateItem(it, allowEmpty); err != nil {
		return nil, err
	}
	caseID, err := CaseID(secret, it.QuestionID)
	if err != nil {
		return nil, err
	}
	ns, err := NamespaceID(secret, it.QuestionID)
	if err != nil {
		return nil, err
	}
	order, times, _ := SessionOrder(it.HaystackDates)
	qt, _ := ParseTime(it.QuestionDate, TimeBasisQuery)
	keys := make([]string, len(order))
	src := SourceNamespace{Schema: SourcesSchema, NamespaceID: ns}
	var convs []any
	ctxIDs := make([]string, len(order))
	bind := CaseBinding{CaseID: caseID, NamespaceID: ns, SnapshotID: SnapshotPrefix + caseID}
	priv := PrivateRow{Schema: PrivateMapSchema, CaseID: caseID, OriginalID: it.QuestionID, QuestionType: it.QuestionType,
		Abstention: it.IsAbstention(), Answer: append(json.RawMessage(nil), it.Answer...),
		AnswerSessionIDs: append([]string(nil), it.AnswerSessionIDs...), Sessions: make([]PrivateSession, len(order))}
	answerSet := map[string]bool{}
	for _, id := range it.AnswerSessionIDs {
		answerSet[id] = true
	}
	for pos, si := range order {
		key, err := SessionKey(secret, it.QuestionID, si, it.HaystackSessionIDs[si])
		if err != nil {
			return nil, err
		}
		keys[si] = key
		ctxIDs[pos] = ContextID(ns, key)
		ss := SourceSession{ID: key, Ordinal: si, Time: times[si]}
		ps := PrivateSession{OpaqueID: key, OriginalID: it.HaystackSessionIDs[si], Ordinal: si,
			IsAnswer: answerSet[it.HaystackSessionIDs[si]], ContextID: ctxIDs[pos]}
		for ti, t := range it.HaystackSessions[si] {
			ss.Turns = append(ss.Turns, SourceTurn{Ordinal: ti, Role: t.Role, Content: t.Content})
			ref := TurnRef{Ordinal: ti, EventID: EventID(ns, key, ti), Revision: 1, PartIndex: 0,
				HasAnswer: t.HasAnswer != nil && *t.HasAnswer}
			if t.Content == "" {
				ref.EventID, ref.Revision, ref.OmittedEmpty = "", 0, true
				bind.OmittedEmptyTurns++
			}
			ps.Turns = append(ps.Turns, ref)
		}
		src.Sessions = append(src.Sessions, ss)
		priv.Sessions[si] = ps
		bind.Contexts = append(bind.Contexts, ContextBinding{SessionID: key, SessionOrdinal: si, ContextID: ctxIDs[pos]})
		tm, _ := time.Parse(time.RFC3339, times[si].Normal)
		convs = append(convs, chatgptConversation(key, it.HaystackSessions[si], tm.Unix()))
	}

	// 1. Import through the chatgpt route into a throw-away store.
	tmp, err := os.MkdirTemp("", "lme-case-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	raw, err := artifact.Marshal(convs)
	if err != nil {
		return nil, err
	}
	snap := filepath.Join(tmp, "snapshot")
	if err := os.Mkdir(snap, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(snap, "conversations.json"), raw, 0o600); err != nil {
		return nil, err
	}
	data := filepath.Join(tmp, "data")
	svc, err := minerva.Open(ctx, data)
	if err != nil {
		return nil, err
	}
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	_, ierr := svc.ImportPath(ctx, auth, Provider, Origin, ns, snap)
	if cerr := svc.Close(); ierr == nil {
		ierr = cerr
	}
	if ierr != nil {
		return nil, fmt.Errorf("case %s: import: %w", caseID, ierr)
	}

	// 2. Export through the existing code.
	exportDir := filepath.Join(caseDir, "export")
	if err := os.MkdirAll(caseDir, 0o700); err != nil {
		return nil, err
	}
	sum, err := minervaexport.Export(ctx, minervaexport.Options{DataDir: data, Conversations: ctxIDs, OutDir: exportDir,
		SnapshotID: bind.SnapshotID, SegmentBytes: segBytes,
		InputFormat: artifact.InputFormat{ID: "e1-opus-input-format/1", SHA256: extract.FrozenInputFormatSHA256}})
	if err != nil {
		return nil, fmt.Errorf("case %s: export: %w", caseID, err)
	}
	if len(sum.Skipped) != 0 || sum.Contexts != len(ctxIDs) {
		return nil, fmt.Errorf("case %s: export skipped or lost contexts (%d of %d, skipped %v)", caseID, sum.Contexts, len(ctxIDs), sum.Skipped)
	}

	// 3. Round-trip audit against the store and the written export.
	segs, err := roundTrip(ctx, data, ns, segBytes, it, order, keys, ctxIDs, times, exportDir)
	if err != nil {
		return nil, fmt.Errorf("case %s: round trip: %w", caseID, err)
	}
	ex, err := artifact.ReadExport(exportDir)
	if err != nil {
		return nil, err
	}

	// 4. Sources artifact and bindings.
	sb, err := MarshalIndented(src)
	if err != nil {
		return nil, err
	}
	if err := artifact.WriteFileSync(filepath.Join(caseDir, "sources.json"), sb); err != nil {
		return nil, err
	}
	bind.SourcesPath, bind.ExportPath = casePaths(caseID)
	bind.SourcesSHA256, bind.ExportManifestSHA256 = artifact.SHA256Hex(sb), ex.ManifestSHA256
	bind.SourceSnapshotSHA256, bind.Segments = ex.Manifest.SourceSnapshotSHA256, segs
	return &CaseOutput{Binding: bind, Segments: segs, Private: priv,
		Question: QuestionRow{Schema: QuestionsSchema, CaseID: caseID, ContextIDs: ctxIDs, Question: it.Question, QuestionDate: qt}}, nil
}

// roundTrip re-reads the store through the public API and compares every turn with the source,
// then checks the written export against a fresh segmentation/1 build and segment.Verify.
func roundTrip(ctx context.Context, data, ns string, segBytes int, it RawItem, order []int, keys, ctxIDs []string,
	times []SessionTime, exportDir string) (int, error) {
	rd, err := minervaexport.OpenReader(ctx, data)
	if err != nil {
		return 0, err
	}
	defer rd.Close()
	ex, err := artifact.ReadExport(exportDir)
	if err != nil {
		return 0, err
	}
	if len(ex.Manifest.Contexts) != len(ctxIDs) {
		return 0, errors.New("export context count differs")
	}
	type pk struct {
		ev   string
		rev  int64
		part int
	}
	uniq := map[pk]bool{}
	total, segTotal := 0, 0
	for pos, si := range order {
		var turns []RawTurn // non-empty turns; ords are their original ordinals
		var ords []int
		for ti, t := range it.HaystackSessions[si] {
			if t.Content != "" {
				turns, ords = append(turns, t), append(ords, ti)
			}
		}
		parts, diag, err := rd.ReadContext(ctx, ctxIDs[pos])
		if err != nil {
			return 0, err
		}
		if diag.Status != minervaexport.StatusOK || len(parts) != len(turns) || diag.VisibleParts != len(turns) {
			return 0, fmt.Errorf("session %d: %d parts for %d turns (status %s)", si, len(parts), len(turns), diag.Status)
		}
		if len(diag.ExcludedEvents)+len(diag.ExcludedParts)+len(diag.AssetParts) != 0 {
			return 0, fmt.Errorf("session %d: store holds excluded events or parts", si)
		}
		for ti, p := range parts {
			if p.EventID != EventID(ns, keys[si], ords[ti]) || p.Revision != 1 || p.PartIndex != 0 {
				return 0, fmt.Errorf("session %d turn %d: unexpected event identity", si, ti)
			}
			if p.Role != turns[ti].Role || !bytes.Equal(p.Text, []byte(turns[ti].Content)) {
				return 0, fmt.Errorf("session %d turn %d: role or bytes differ", si, ti)
			}
			if p.Time == nil || *p.Time != times[si].Normal {
				return 0, fmt.Errorf("session %d turn %d: time differs", si, ti)
			}
			k := pk{p.EventID, p.Revision, p.PartIndex}
			if uniq[k] {
				return 0, fmt.Errorf("session %d turn %d: duplicate canonical part", si, ti)
			}
			uniq[k] = true
			total++
		}
		res, err := segment.Build(ctxIDs[pos], parts, segBytes)
		if err != nil {
			return 0, err
		}
		if err := segment.Verify(ctxIDs[pos], parts, res); err != nil {
			return 0, err
		}
		mc := ex.Manifest.Contexts[pos]
		if mc.ContextID != ctxIDs[pos] || len(mc.Segments) != len(res.Segments) {
			return 0, fmt.Errorf("session %d: export context or segment count differs", si)
		}
		for i, s := range res.Segments {
			if mc.Segments[i].SegmentID != s.ID || mc.Segments[i].WireInputSHA256 != artifact.SHA256Hex(s.Wire) {
				return 0, fmt.Errorf("session %d: exported segment %d differs from segmentation/1", si, i)
			}
		}
		segTotal += len(res.Segments)
	}
	if total != len(uniq) {
		return 0, errors.New("canonical part count mismatch")
	}
	want := 0
	for _, s := range it.HaystackSessions {
		for _, t := range s {
			if t.Content != "" {
				want++
			}
		}
	}
	if total != want {
		return 0, fmt.Errorf("%d canonical parts for %d turns", total, want)
	}
	return segTotal, nil
}
