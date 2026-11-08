package longmemeval

import "testing"

func TestPinnedMinervaIDs(t *testing.T) {
	const wantCtx, wantEvt = "conv_90539a7355f261c89dc44f4171d9cbd1109e6eee936f5a5b7e863e4c2430a791", "evt_301c2ed27bc499cdaa7cea5b661392ab662836ac14e6a300e80faa4f9ad6e334"
	if got := ContextID("ns_pin", "sess_pin"); got != wantCtx {
		t.Errorf("ctx %s", got)
	}
	if got := EventID("ns_pin", "sess_pin", 2); got != wantEvt {
		t.Errorf("evt %s", got)
	}
}
