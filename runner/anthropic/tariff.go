package anthropic

import (
	"encoding/json"

	"github.com/YegorMy/minerva/runner"
)

// The price table applies the standard, global, synchronous tariff. The request pins it
// (service_tier standard_only, inference_geo global, no speed) and the response is checked:
// a reported service_tier or speed other than "standard" voids the tariff, so billing is
// uncertain and the reserve stays held. Absent fields change nothing (the request pin is the
// basis). inference_geo is not a billing condition: pricing follows the requested geo, and
// the reported value is never copied anywhere.

const pinnedInferenceGeo = "global"

// nonstandardTier reports whether the raw usage object names a non-standard service tier or
// speed. A present value that is not the string "standard" (including null) counts.
func nonstandardTier(rawUsage json.RawMessage) bool {
	var m map[string]json.RawMessage
	if len(rawUsage) == 0 || json.Unmarshal(rawUsage, &m) != nil {
		return false
	}
	for _, k := range []string{"service_tier", "speed"} {
		raw, has := m[k]
		if !has {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) != nil || s != "standard" {
			return true
		}
	}
	return false
}

// tariffGuard replaces any billing statement by uncertain/nonstandard_tier when off is set.
func tariffGuard(bs *runner.BillingBasis, off bool) *runner.BillingBasis {
	if !off {
		return bs
	}
	return basis(runner.BillingUncertain, runner.EvidenceNonstandardTier)
}
