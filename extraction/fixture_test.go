package extraction

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/YegorMy/minerva/model"
)

func sh(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func ptr[T any](v T) *T { return &v }

const (
	textE1 = "I moved to Berlin last week and I like it here."
	// e2 is one long part; its slice [5,29) is what the model saw.
	partE2 = "abcde Please remember my cat is called Mia. Also: the cat likes fish. tail"
)

var (
	e1Time = time.Date(2026, 3, 28, 21, 30, 0, 0, time.UTC) // 2026-03-29 00:30 in Moscow
	e4Time = time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
)

func testWindow() model.WindowRef {
	e2Start, e2End := 6, 43 // "Please remember my cat is called Mia." plus nothing else
	return model.WindowRef{
		Key: "wk1", WireSHA256: sh("wire"), WireBytes: 100,
		Slices: []model.WindowSlice{
			{Alias: "e1#1/0", EventID: "e1", Role: "user", EventRevision: 1, PartIndex: 0, Start: 0, End: len(textE1), PartSHA256: sh("p-e1"), OccurredAt: &e1Time, Zone: "Europe/Moscow"},
			{Alias: "e2#1/0@6-43", EventID: "e2", Role: "assistant", EventRevision: 1, PartIndex: 0, Start: e2Start, End: e2End, Sliced: true, PartSHA256: sh("p-e2")},
			{Alias: "e3#2/1", EventID: "e3", Role: "user", EventRevision: 2, PartIndex: 1, Start: 0, End: 11, PartSHA256: sh("p-e3")},
			{Alias: "e4#1/0", EventID: "e4", Role: "user", EventRevision: 1, PartIndex: 0, Start: 0, End: 9, PartSHA256: sh("p-e4"), OccurredAt: &e4Time, Zone: ""},
		},
	}
}

func testTexts() map[string]string {
	return map[string]string{
		"e1#1/0":      textE1,
		"e2#1/0@6-43": partE2[6:43],
		"e3#2/1":      "aa and aaa!",
		"e4#1/0":      "tomorrow!",
	}
}

func testReader(texts map[string]string) SliceReader {
	return func(s model.WindowSlice) ([]byte, error) {
		t, ok := texts[s.Alias]
		if !ok {
			return nil, fmt.Errorf("no text for %s", s.Alias)
		}
		return []byte(t), nil
	}
}

func baseItem(id string, ev ...ItemEvidence) ExtractionItem {
	if len(ev) == 0 {
		ev = []ItemEvidence{{Alias: "e1#1/0", Quote: "Berlin"}}
	}
	return ExtractionItem{LocalID: id, Statement: "stmt " + id, Basis: "reported", RecordKind: model.RecordFact, Actor: "user",
		Scope: ItemScope{Kind: "unknown"}, OccurredAt: ItemTime{Kind: TimeUnknown}, ValidFrom: ItemTime{Kind: TimeUnknown}, Evidence: ev}
}

func out(items ...ExtractionItem) ExtractionOutput {
	if items == nil {
		items = []ExtractionItem{}
	}
	return ExtractionOutput{SchemaVersion: OutputSchemaVersion, Items: items}
}

func params() MapParams {
	return MapParams{SpaceID: "sp", HomeContext: "ctx-conv1", WorkKey: sh("work"), Epoch: 1, Window: testWindow(), Read: testReader(testTexts()), Resolver: model.ResolverVersion}
}
