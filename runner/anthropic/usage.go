package anthropic

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"

	"aluna/minerva/runner"
)

var uintRE = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

// usageFields reads a non-negative integer member. present=false when the key is absent;
// ok=false when it is present but null, negative, fractional, a string or out of range.
func usageField(m map[string]json.RawMessage, key string) (v int64, present, ok bool) {
	raw, has := m[key]
	if !has {
		return 0, false, true
	}
	s := string(raw)
	if !uintRE.MatchString(s) {
		return 0, true, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, true, false
	}
	return n, true, true
}

func addChecked(a, b int64) (int64, bool) {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return 0, false
	}
	return a + b, true
}

// parsedUsage is the normalised provider usage and the fallback marker found next to it.
type parsedUsage struct {
	usage    runner.Usage // counters only; nil fields when invalid
	valid    bool         // false: the whole usage is unknown
	fallback bool         // usage.iterations names a fallback_message
}

// parseUsage normalises the raw usage object (see the package comment). Anthropic's
// input_tokens counts only fresh tokens; the runner wants the whole prompt, so
// InputTokens = input + cache_read + cache_creation. Any missing required, null, negative,
// fractional or overflowing counter makes the whole usage unknown, never zero.
func parseUsage(raw json.RawMessage) parsedUsage {
	var m map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil || m == nil {
		return parsedUsage{}
	}
	var res parsedUsage
	if its, ok := m["iterations"]; ok {
		var items []map[string]json.RawMessage
		if json.Unmarshal(its, &items) == nil {
			for _, it := range items {
				var typ string
				if json.Unmarshal(it["type"], &typ) == nil && typ == "fallback_message" {
					res.fallback = true
				}
			}
		}
	}
	in, hasIn, okIn := usageField(m, "input_tokens")
	out, hasOut, okOut := usageField(m, "output_tokens")
	cr, _, okCR := usageField(m, "cache_read_input_tokens")
	cc, _, okCC := usageField(m, "cache_creation_input_tokens")
	if !hasIn || !hasOut || !okIn || !okOut || !okCR || !okCC {
		return res
	}
	var oneH *int64
	if cacheCreation, ok := m["cache_creation"]; ok && string(cacheCreation) != "null" {
		var bd map[string]json.RawMessage
		if json.Unmarshal(cacheCreation, &bd) != nil || bd == nil {
			return res
		}
		h5, has5, ok5 := usageField(bd, "ephemeral_5m_input_tokens")
		h1, has1, ok1 := usageField(bd, "ephemeral_1h_input_tokens")
		if !ok5 || !ok1 {
			return res
		}
		if has5 && has1 {
			sum, ok := addChecked(h5, h1)
			if !ok || sum != cc {
				return res // the TTL split must add up to the total
			}
			oneH = &h1
		}
	}
	if oneH == nil && cc == 0 {
		z := int64(0)
		oneH = &z
	}
	total, ok := addChecked(in, cr)
	if ok {
		total, ok = addChecked(total, cc)
	}
	if !ok {
		return res
	}
	res.valid = true
	res.usage = runner.Usage{InputTokens: &total, OutputTokens: &out, CacheReadTokens: &cr, CacheWriteTokens: &cc, CacheWrite1hTokens: oneH}
	return res
}
