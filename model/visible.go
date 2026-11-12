package model

// VisibleEvent is the visible-parts/2 event gate. Provider message kinds are
// explicit; tool/analysis/runtime/subagent events never become extraction input.
func VisibleEvent(role, kind string) bool {
	if kind == "document" {
		return role == "user" || role == "assistant" || role == "other"
	}
	if role != "user" && role != "assistant" {
		return false
	}
	switch kind {
	case "text", "multimodal_text", "audio_transcription", "response_item":
		return true
	case "user", "assistant":
		return role == kind
	}
	return false
}

// TextCoverage counts normalized message-text segments, not raw/tool bytes.
// Bytes are UTF-8 bytes. Excluded text is retained without being indexed or used
// by P2. Counters contain no transcript content.
type TextCount struct {
	Parts int64 `json:"parts"`
	Bytes int64 `json:"bytes"`
}

type TextCoverage struct {
	Visible  TextCount            `json:"visible"`
	Excluded map[string]TextCount `json:"excluded,omitempty"`
}

func (c *TextCoverage) Add(v TextCoverage) {
	c.Visible.Parts += v.Visible.Parts
	c.Visible.Bytes += v.Visible.Bytes
	for reason, n := range v.Excluded {
		if c.Excluded == nil {
			c.Excluded = map[string]TextCount{}
		}
		p := c.Excluded[reason]
		p.Parts += n.Parts
		p.Bytes += n.Bytes
		c.Excluded[reason] = p
	}
}
