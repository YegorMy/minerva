package sqlite

import (
	"fmt"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
)

// A synthetic Aluna journal imported in pieces into a real store, as the sync would.
type areaJournal struct {
	t    *testing.T
	f    *fx
	key  model.TaskConversationKey
	conv string
	rows []string
	runs int
	text bool // give each row a text part, so that a search index can hold it
}

func newAreaJournal(t *testing.T, f *fx, name string) *areaJournal {
	key := model.TaskConversationKey{SpaceID: "a", Provider: "aluna", Origin: "mac", ExternalID: "aluna:session:" + name}
	return &areaJournal{t: t, f: f, key: key, conv: taskConversationID(key)}
}

// row is one journal line; the numbers of the lines are the ordinals.
func row(role, kind, turn, data string) string {
	if data == "" {
		data = "{}"
	}
	return fmt.Sprintf(`{"role":%q,"kind":%q,"turn_id":%q,"data":%s}`, role, kind, turn, data)
}

func pick(by, id, turn string) string {
	return row("system", "area_select", turn, fmt.Sprintf(`{"context_id":%q,"by":%q}`, id, by))
}

func (j *areaJournal) add(rows ...string) { j.rows = append(j.rows, rows...) }

// commit imports the lines from..to (1-based) as one run of its own.
func (j *areaJournal) commit(from, to int) {
	j.t.Helper()
	j.runs++
	name := fmt.Sprintf("%s-%d", j.key.ExternalID, j.runs)
	artifact := app.Artifact{ID: name, SpaceID: "a", Digest: hexSHA(name), Blob: hexSHA(name + "-blob")}
	run, err := j.f.s.BeginImport(j.f.ctx, owner, "a", "aluna", "mac", name, []app.Artifact{artifact})
	if err != nil {
		j.t.Fatal(err)
	}
	batch := app.Batch{Conversations: []model.Conversation{{ID: j.conv, SpaceID: "a", Provider: "aluna", Origin: "mac", ExternalID: j.key.ExternalID}}}
	for n := from; n <= to; n++ {
		external := fmt.Sprintf("e%06d", n)
		batch.Events = append(batch.Events, model.Event{
			ID: app.EventID("a", "aluna", "mac", j.key.ExternalID, external), ConversationID: j.conv, ExternalID: external,
			ArtifactID: artifact.ID, Ordinal: int64(n), Locator: external, Raw: []byte(j.rows[n-1]),
			// The adapter's role is not the journal's: the segments must read the raw.
			Role: "system", Kind: "x",
		})
		if j.text {
			batch.Events[len(batch.Events)-1].Parts = []model.Part{{Kind: "text", Text: "row " + external}}
		}
	}
	if _, err := j.f.s.CommitBatch(j.f.ctx, owner, run, "a", batch); err != nil {
		j.t.Fatal(err)
	}
}

func (j *areaJournal) revise(n int, raw string) {
	j.rows[n-1] = raw
	j.commit(n, n)
}

// segments is "first-last:Name" for each segment, in order.
func (j *areaJournal) segments(names map[string]string) string {
	j.t.Helper()
	rows, err := j.f.s.db.Query("SELECT first_ordinal,last_ordinal,area_id FROM journal_area_segments WHERE conversation_id=? ORDER BY first_ordinal", j.conv)
	if err != nil {
		j.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var first, last int
		var id string
		if err := rows.Scan(&first, &last, &id); err != nil {
			j.t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%d-%d:%s", first, last, names[id]))
	}
	return strings.Join(out, " ")
}

func (j *areaJournal) want(names map[string]string, want string) {
	j.t.Helper()
	if got := j.segments(names); got != want {
		j.t.Fatalf("segments %q, want %q", got, want)
	}
}

func newArea(t *testing.T, f *fx, name string, parents ...string) string {
	t.Helper()
	w := model.ContextWrite{SpaceID: "a", Action: "create", Name: name, ParentIDs: parents}
	if len(parents) > 0 {
		w.RequestID, w.Source = "area-"+name, &model.TaskSourceChoice{Kind: "self"}
	}
	a, err := f.s.WriteOwnerContext(f.ctx, owner, w)
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

func ctxStart(id string) string {
	return row("system", "window_start", "", fmt.Sprintf(`{"context_id":%q}`, id))
}

func in(turn string) string  { return row("owner", "message", turn, "") }
func out(turn string) string { return row("aluna", "message", turn, "") }
func end(turn string) string { return row("system", "turn_completed", turn, "") }
func names(kv ...string) map[string]string {
	m := map[string]string{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

// An answer has the area of its record; the question that moved Aluna to B is in B only once its
// turn has ended, however the end was imported, and never in A.
func TestJournalAreaAnswersAndSeparateEnd(t *testing.T) {
	f := bfx(t)
	a, b := newArea(t, f, "A"), newArea(t, f, "B")
	n := names(a, "A", b, "B")
	j := newAreaJournal(t, f, "ab")
	j.add(ctxStart(a), in("t1"), out("t1"), end("t1"), // 1-4
		in("t2"), pick("aluna", b, "t2"), out("t2")) // 5-7: the end of t2 is not here yet
	j.commit(1, 7)
	j.want(n, "2-3:A 7-7:B")
	j.add(end("t2")) // 8
	j.commit(8, 8)
	j.want(n, "2-3:A 5-7:B")
	// B and back to A inside one turn: the answers before and after the move differ.
	j.add(in("t3"), out("t3"), pick("aluna", a, "t3"), out("t3"), end("t3")) // 9-13
	j.commit(9, 13)
	j.want(n, "2-3:A 5-7:B 9-9:A 10-10:B 12-12:A")
	// An end that comes after the next input does not take the next input in.
	j.add(in("t4"), in("t5"), end("t4"), out("t5"), end("t5")) // 14-18
	j.commit(14, 18)
	j.want(n, "2-3:A 5-7:B 9-9:A 10-10:B 12-17:A")
}

// A choice at the start, the owner's choice in the middle of a turn and Aluna's after it.
func TestJournalAreaOpenOwnerAndAlunaChoices(t *testing.T) {
	f := bfx(t)
	a, b, c := newArea(t, f, "A"), newArea(t, f, "B"), newArea(t, f, "C")
	n := names(a, "A", b, "B", c, "C")
	j := newAreaJournal(t, f, "choices")
	j.add(row("system", "window_start", "", ""), // 1: no area and no name: a break
		in("t1"), pick("open", a, ""), out("t1"), end("t1"), // 2-5: the open choice follows the input it began
		in("t2"), pick("owner", b, ""), out("t2"), end("t2"), // 6-9: the owner's choice waits for the next input
		in("t3"), out("t3"), end("t3"), // 10-12
		in("t4"), pick("owner", a, ""), pick("aluna", c, "t4"), out("t4"), end("t4"), // 13-17: hers is the later
		in("t5"), out("t5"), end("t5")) // 18-20
	j.commit(1, 20)
	j.want(n, "2-8:A 10-11:B 13-19:C")
	// With the open choice alone, the input before it is not moved to a later area.
	k := newAreaJournal(t, f, "late")
	k.add(row("system", "window_start", "", ""), in("t1"), out("t1"), end("t1"), pick("open", a, ""), in("t2"), out("t2"), end("t2"))
	k.commit(1, 8)
	k.want(n, "6-7:A")
}

// A window with no area and no name breaks the area; a name that is empty changes nothing. A
// supplemental chat's input has the area of its own pointers, an empty one included.
func TestJournalAreaWindowsAndSupplementalInputs(t *testing.T) {
	f := bfx(t)
	a, b := newArea(t, f, "A"), newArea(t, f, "B")
	n := names(a, "A", b, "B")
	broken := newAreaJournal(t, f, "broken")
	broken.add(ctxStart(a), in("t1"), out("t1"), end("t1"),
		row("system", "window_start", "", `{"window":2}`), // fc4f87d: neither context_id nor context
		in("t2"), out("t2"), end("t2"))
	broken.commit(1, 8)
	broken.want(n, "2-3:A")
	old := newAreaJournal(t, f, "oldwindow")
	old.add(ctxStart(a), in("t1"), out("t1"), end("t1"),
		row("system", "window_start", "", `{"window":2,"context":""}`), // an old window of no name
		in("t2"), out("t2"), end("t2"))
	old.commit(1, 8)
	old.want(n, "2-7:A")
	child := newAreaJournal(t, f, "child")
	child.add(row("system", "window_start", "", ""),
		row("agent", "message", "t1", fmt.Sprintf(`{"pointers":{"area_id":%q}}`, a)), pick("parent", a, ""), out("t1"), end("t1"), // 2-5
		row("agent", "message", "t2", `{"pointers":{"area_id":""}}`), pick("parent", "", ""), out("t2"), end("t2"), // 6-9: none
		row("agent", "message", "t3", fmt.Sprintf(`{"pointers":{"area_id":%q}}`, b)), pick("parent", b, ""), out("t3"), end("t3")) // 10-13
	child.commit(1, 13)
	child.want(n, "2-4:A 10-12:B")
}

// An old name is resolved once, by the graph at that time: a pair of old records is one choice that
// waits for the next input, however it is imported, and a later namesake or area changes nothing.
func TestJournalAreaOldNamesResolveOnce(t *testing.T) {
	f := bfx(t)
	alpha, beta := newArea(t, f, "Alpha"), newArea(t, f, "Beta")
	n := names(alpha, "Alpha", beta, "Beta")
	named := func(kind, name string) string { return row("system", kind, "", fmt.Sprintf(`{"context":%q}`, name)) }
	j := newAreaJournal(t, f, "names")
	j.add(named("window_start", " alpha "), in("t1"), out("t1"), end("t1"), // 1-4
		in("t2"), row("memory", "context", "", `{"context":"Beta","status":"ok"}`), // 5-6: the first of the pair
		named("context", "Beta"), out("t2"), end("t2"), // 7-9
		in("t3"), out("t3"), end("t3")) // 10-12
	j.commit(1, 6)
	j.commit(7, 8) // the second of the pair is imported apart; t2 has not ended yet
	j.want(n, "2-3:Alpha 8-8:Alpha")
	j.commit(9, 12)
	j.want(n, "2-8:Alpha 10-11:Beta")
	// A namesake of Alpha under another area changes nothing; an old empty name takes the area off.
	parent := newArea(t, f, "Parent")
	newArea(t, f, "Alpha", parent)
	j.add(in("t4"), out("t4"), end("t4"), named("context", ""), in("t5"), out("t5"), end("t5")) // 13-19
	j.commit(13, 19)
	j.want(n, "2-8:Alpha 10-14:Beta")
	// The ambiguous name is unknown the first time it is read, and stays so.
	amb := newAreaJournal(t, f, "ambiguous")
	amb.add(named("window_start", "Alpha"), in("t1"), out("t1"), end("t1"), named("window_start", "Gamma"), in("t2"), out("t2"), end("t2"))
	amb.commit(1, 8)
	amb.want(n, "")
	gamma := newArea(t, f, "Gamma")
	n[gamma] = "Gamma"
	amb.add(in("t3"), out("t3"), end("t3"))
	amb.commit(9, 11)
	amb.want(n, "")
}

// A store from before 039 resolves the old names once, by the graph it has, and fills the segments
// of ID journals. After it, a namesake changes nothing.
func TestJournalAreaMigrationAndNamesake(t *testing.T) {
	f := bfx(t)
	alpha, beta := newArea(t, f, "Alpha"), newArea(t, f, "Beta")
	n := names(alpha, "Alpha", beta, "Beta")
	old := newAreaJournal(t, f, "oldnames")
	old.add(row("system", "window_start", "", `{"context":"alpha"}`), in("t1"), out("t1"), end("t1"))
	old.commit(1, 4)
	byID := newAreaJournal(t, f, "ids")
	byID.add(ctxStart(beta), in("t1"), out("t1"), end("t1"), in("t2"), pick("aluna", alpha, "t2"), out("t2"), end("t2"))
	byID.commit(1, 8)
	down := func() {
		t.Helper()
		if _, err := f.s.db.Exec(`DROP TABLE journal_area_state; DROP TABLE journal_area_segments; DROP TABLE journal_area_marks; PRAGMA user_version=38;`); err != nil {
			t.Fatal(err)
		}
		f.reopen()
	}
	down()
	old.want(n, "2-3:Alpha")
	byID.want(n, "2-3:Beta 5-7:Alpha")
	if count(t, f.s, "SELECT count(*) FROM pragma_foreign_key_check") != 0 {
		t.Fatal("foreign keys")
	}
	// Reading it again later, with a namesake in the graph, gives the same: the name was resolved.
	newArea(t, f, "Alpha", newArea(t, f, "Parent"))
	old.add(in("t2"), out("t2"), end("t2"))
	old.commit(5, 7)
	old.want(n, "2-6:Alpha")
	// A migration that reads the name now finds two areas, so it is unknown.
	down()
	old.want(n, "")
	byID.want(n, "2-3:Beta 5-7:Alpha")
}

// A new revision of a row, and the deletion of the run that brought it, fold the conversation again.
func TestJournalAreaRevisionAndDeletion(t *testing.T) {
	f := bfx(t)
	a, b := newArea(t, f, "A"), newArea(t, f, "B")
	n := names(a, "A", b, "B")
	j := newAreaJournal(t, f, "revisions")
	j.add(ctxStart(a), in("t1"), out("t1"), end("t1"))
	j.commit(1, 3)
	j.want(n, "3-3:A")
	j.commit(4, 4) // the end of the turn comes with the next run
	j.want(n, "2-3:A")
	j.revise(4, row("system", "notice", "", "")) // the end is no end
	j.want(n, "3-3:A")
	j.revise(4, end("t1"))
	j.want(n, "2-3:A")
	j.revise(1, ctxStart(b))
	j.want(n, "2-3:B")
	if n := count(t, f.s, "SELECT count(*) FROM journal_area_marks WHERE conversation_id=?", j.conv); n != 4 {
		t.Fatal("one mark per live row, got", n)
	}
	// Deleting the run of the answer drops it from the segment.
	if _, err := f.s.DeleteArtifact(f.ctx, owner, fmt.Sprintf("%s-%d", j.key.ExternalID, 2)); err != nil { // the run of line 4
		t.Fatal(err)
	}
	j.want(n, "3-3:B")
}

// A journal brought in pieces, with the turns cut at the borders, gives the segments of one import,
// and what was settled long ago is neither deleted nor changed again.
func TestJournalAreaAppendContinuesFromSettledPoint(t *testing.T) {
	f := bfx(t)
	a, b := newArea(t, f, "A"), newArea(t, f, "B")
	n := names(a, "A", b, "B")
	rows := []string{ctxStart(a), in("t1"), out("t1"), end("t1"), ctxStart(b), in("t2"), out("t2"), end("t2"), in("t3"), out("t3"), end("t3")}
	j := newAreaJournal(t, f, "append")
	j.add(rows...)
	j.commit(1, 4)
	j.want(n, "2-3:A")
	if _, err := f.s.db.Exec(`CREATE TRIGGER keep_old BEFORE DELETE ON journal_area_segments WHEN OLD.first_ordinal=2
 BEGIN SELECT RAISE(ABORT,'closed segment deleted'); END;
 CREATE TRIGGER keep_old_up BEFORE UPDATE ON journal_area_segments WHEN OLD.first_ordinal=2
 BEGIN SELECT RAISE(ABORT,'closed segment rewritten'); END`); err != nil {
		t.Fatal(err)
	}
	j.commit(5, 7) // the input of t2 has no end yet: a break, only its answer is B
	j.want(n, "2-3:A 7-7:B")
	j.commit(8, 9) // the end comes, and t3 has begun
	j.want(n, "2-3:A 6-7:B")
	j.commit(10, 10) // its answer, and the end is still to come
	j.want(n, "2-3:A 6-7:B 10-10:B")
	j.commit(11, 11) // the end joins the input and the answer to the segment before
	j.want(n, "2-3:A 6-10:B")

	whole := newAreaJournal(t, f, "append-whole")
	whole.add(rows...)
	whole.commit(1, 11)
	whole.want(n, j.segments(n))
}

// A correction in the open tail of a turn moves its last answers to another area: the older
// segment that joined them ends where the fold now says, with or without the end of the turn.
func TestJournalAreaShortenOpenTail(t *testing.T) {
	f := bfx(t)
	a, b := newArea(t, f, "A"), newArea(t, f, "B")
	n := names(a, "A", b, "B")
	j := newAreaJournal(t, f, "shorten")
	j.add(ctxStart(a), in("t1"), out("t1"), end("t1"), // 1-4
		row("system", "wake", "t2", ""), row("system", "notice", "t2", ""), out("t2")) // 5-7: no end of t2 yet
	j.commit(1, 7)
	j.want(n, "2-7:A")
	j.revise(6, pick("aluna", b, "t2")) // the notice was no mark; now Aluna has moved to B
	j.want(n, "2-3:A 7-7:B")
	j.add(end("t2")) // 8
	j.commit(8, 8)
	j.want(n, "2-3:A 7-7:B")
}
