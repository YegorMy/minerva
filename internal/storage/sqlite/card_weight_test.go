package sqlite

import "testing"

func TestCardWeightsAndDecay(t *testing.T) {
	const now int64 = 2000000000
	for _, half := range []float64{60, 180} {
		if got := cardDecay(now-int64(half)*86400, now, half); got != .5 {
			t.Fatal(half, got)
		}
		if cardDecay(unknownCardTime, now, half) != 0 || cardDecay(now+86400, now, half) != 1 {
			t.Fatal(half)
		}
	}
	for _, tc := range []struct {
		s    cardStrength
		b, w float64
	}{
		{cardStrength{explicit: 1, reads: 100}, 2, 2},
		{cardStrength{explicit: 1, mentions: 1, reads: 1}, 3, 3.375},
		{cardStrength{explicit: 10, mentions: .25, reads: 100}, 20.25, 20.5},
	} {
		b, w := tc.s.weights()
		if b != tc.b || w != tc.w {
			t.Fatal(tc, b, w)
		}
	}
}

func TestCardAliasRetainsOriginalUnicodeSpan(t *testing.T) {
	var lex cardLexicon
	lex.add("alice тест")
	var got string
	lex.match("напиши ⒶLICE  ТЕСТ!", func(_, raw string) { got = raw })
	if got != "ⒶLICE  ТЕСТ" {
		t.Fatal(got)
	}
}

func TestCardFirstSurvivingRead(t *testing.T) {
	f := newFx(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	signal := func(event, turn, path string, ordinal, stamp int) {
		exec("INSERT INTO card_journal_signals VALUES(?,'s','conversation',?,?,'card',?,?)", event, turn, ordinal, path, stamp)
	}
	// Separate arrival batches, including a read delivered before its show.
	signal("r2", "t2", "", 4, 10)
	signal("s2", "t2", "path", 3, 10)
	signal("s1", "t1", "path", 1, 20)
	signal("r1", "t1", "", 2, 20)
	first := func(want string, stamp int) {
		t.Helper()
		var read string
		var at int
		if err := f.s.db.QueryRow("SELECT opened,stamp FROM card_use_first").Scan(&read, &at); err != nil || read != want || at != stamp {
			t.Fatal(read, at, err)
		}
	}
	first("r1", 20)
	exec("DELETE FROM card_journal_signals WHERE event='s1'")
	first("r2", 10)
	exec("DELETE FROM card_journal_signals WHERE event='r2'")
	var n int
	if err := f.s.db.QueryRow("SELECT count(*) FROM card_use_first").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestAliasPathOmitsName(t *testing.T) {
	p := aliasCardPath("owner", "денис", "card1")
	decoded, ok := unpackCardPath(p.id())
	if !ok || decoded != p || decoded.From == "денис" || p == aliasCardPath("owner", "денисов", "card1") {
		t.Fatal("alias path did not distinguish names privately")
	}
}
