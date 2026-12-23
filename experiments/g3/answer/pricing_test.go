package answer_test

import (
	"testing"

	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/pricetable"
	"github.com/YegorMy/minerva/runner"
)

func TestG09ProductionRequestMatchesTheCaps(t *testing.T) {
	r := answer.ProductionRequest(testProfile())
	l := r.Limits
	if l.MaxInputBytes != answer.MaxInputBytes || l.MaxOutputBytes != answer.MaxOutputBytes || l.MaxOutputTokens != answer.MaxOutputTokens {
		t.Fatalf("limits %+v", l)
	}
	if answer.MaxInputBytes != 65536 || answer.MaxOutputBytes != 32768 || answer.MaxOutputTokens != 16000 || answer.MaxCitations != 32 || answer.MaxAnswerRunes != 4096 || answer.MaxQueryBytes != 2048 {
		t.Fatal("C1 caps changed")
	}
}

func TestG09AnswerReserveCoversProductionLimits(t *testing.T) {
	p := testProfile()
	// The P2 reserve (24 KiB inputs) cannot price a 64 KiB answer call: Table.Reserve refuses.
	p2 := reserveFile(t, p, 24576, 16000, goodReserve)
	tbl, err := pricetable.Parse(p2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tbl.Reserve(p, answer.ProductionRequest(p)); err == nil {
		t.Fatal("fixture: the 24 KiB reserve priced a 64 KiB request")
	}
	if _, err := answer.ReserveFor(p2, p); err == nil {
		t.Fatal("ReserveFor accepted a table that does not cover the production input")
	}
	// covering exactly 64 KiB without the framing allowance is not enough
	if _, err := answer.ReserveFor(reserveFile(t, p, 65536, 16000, goodReserve), p); err == nil {
		t.Fatal("applicability without framing accepted")
	}
	if _, err := answer.ReserveFor(reserveFile(t, p, 65536+answer.FramingBytes, 8000, goodReserve), p); err == nil {
		t.Fatal("applicability below 16000 output tokens accepted")
	}
	got, err := answer.ReserveFor(reserveFile(t, p, 65536+answer.FramingBytes, 16000, goodReserve), p)
	if err != nil || got != goodReserve {
		t.Fatalf("AnswerReserve: %d %v", got, err)
	}
}

func TestG09ReserveMustCoverTheWorstCaseAndNeverBeZero(t *testing.T) {
	p := testProfile()
	// worst case at the fixture rates is 13.36e9 pico; a smaller fixed reserve is not conservative
	if _, err := answer.ReserveFor(reserveFile(t, p, 65536+answer.FramingBytes, 16000, 13_000_000_000), p); err == nil {
		t.Fatal("a reserve below the worst-case cost was accepted")
	}
	if _, err := answer.ReserveFor([]byte(`{"version":"price-table/1","entries":[]}`), p); err == nil {
		t.Fatal("empty table accepted")
	}
	if _, err := answer.ReserveFor([]byte(`not json`), p); err == nil {
		t.Fatal("garbage accepted")
	}
	other := p
	other.Model = "another-model"
	if _, err := answer.ReserveFor(reserveFile(t, p, 65536+answer.FramingBytes, 16000, goodReserve), other); err == nil {
		t.Fatal("a table for another runner profile priced this one")
	}
	_ = runner.Request{}
}
