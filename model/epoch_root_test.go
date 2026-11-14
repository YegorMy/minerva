package model

import "testing"

func TestEpochRootGolden(t *testing.T) {
	for _, tc := range []struct {
		epoch int64
		id    string
	}{{1, "work:1"}, {12345, "work:12345"}, {9223372036854775807, "work:9223372036854775807"}} {
		if got := EpochRoot(WorkEpoch{WorkKey: "work", Epoch: tc.epoch}); got != (ArtifactRoot{Kind: "epoch", ID: tc.id}) {
			t.Fatalf("epoch %d: %+v", tc.epoch, got)
		}
	}
}
