package model

import (
	"encoding/json"
	"testing"
)

func TestGuardSourcesGolden(t *testing.T) {
	w := WindowRef{Slices: []WindowSlice{
		{EventID: "a", EventRevision: 3, PartIndex: 0, PartSHA256: "first"},
		{EventID: "a", EventRevision: 3, PartIndex: 2, PartSHA256: "third"},
		{EventID: "b", EventRevision: 1, PartIndex: 1, PartSHA256: "second"},
	}}
	got, err := json.Marshal(GuardSources(w))
	const want = `[{"event_id":"a","revision":3,"part_sha256":["first","","third"]},{"event_id":"b","revision":1,"part_sha256":["","second"]}]`
	if err != nil || string(got) != want {
		t.Fatalf("guard source bytes: %s (%v)", got, err)
	}
}
