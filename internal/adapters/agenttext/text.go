// Package agenttext normalizes message text shared by Claude and Codex imports.
// Excluded bytes remain canonical parts and in raw artifacts; P2 and indexes only
// consume text parts. Splits keep exact source substrings, including whitespace.
package agenttext

import (
	"strings"
	"unicode"

	"aluna/minerva/model"
)

// Normalize excludes runtime messages and known leading runtime wrappers. It
// preserves the remainder of a mixed block and independent sibling text blocks.
func Normalize(parts []model.Part, role, reason string, meta bool) ([]model.Part, model.TextCoverage) {
	var out []model.Part
	c := model.TextCoverage{}
	if reason == "" && role != "user" && role != "assistant" {
		reason = "role"
	}
	if reason == "" && role == "user" && meta {
		reason = "meta"
	}
	for _, p := range parts {
		if p.Kind != "text" || p.Text == "" {
			out = append(out, p)
			continue
		}
		add := func(text, why string) {
			q := p
			q.Text = text
			n := model.TextCount{Parts: 1, Bytes: int64(len(text))}
			if why == "" {
				c.Visible.Parts++
				c.Visible.Bytes += n.Bytes
			} else {
				q.Kind = why + "_text"
				if c.Excluded == nil {
					c.Excluded = map[string]model.TextCount{}
				}
				v := c.Excluded[why]
				v.Parts++
				v.Bytes += n.Bytes
				c.Excluded[why] = v
			}
			out = append(out, q)
		}
		if reason != "" {
			add(p.Text, reason)
			continue
		}
		text := p.Text
		if role == "user" {
			for text != "" {
				n := injectedPrefix(text)
				if n == 0 {
					break
				}
				add(text[:n], "injected")
				text = text[n:]
			}
		}
		if text != "" {
			add(text, "")
		}
	}
	return out, c
}

// These are provider runtime prefixes, not a general XML or Markdown filter.
// An unclosed recognized block stays excluded; an unknown prefix stays visible.
func injectedPrefix(text string) int {
	s := strings.TrimLeftFunc(text, unicode.IsSpace)
	for _, prefix := range []string{"Caveat:", "[Request interrupted"} {
		if strings.HasPrefix(s, prefix) {
			return len(text)
		}
	}
	if strings.HasPrefix(s, "# AGENTS.md") {
		if end := strings.Index(s, "</INSTRUCTIONS>"); end >= 0 {
			return len(text) - len(s) + end + len("</INSTRUCTIONS>")
		}
		return len(text)
	}
	for _, prefix := range []string{"system-reminder", "command-", "local-command", "environment_context", "user_instructions", "user-prompt", "permissions", "turn_aborted", "INSTRUCTIONS", "collaboration_mode", "skill", "skills_instructions", "hook", "task-notification", "subagent"} {
		if !strings.HasPrefix(s, "<"+prefix) {
			continue
		}
		next := s[len(prefix)+1:]
		if !strings.HasSuffix(prefix, "-") && next != "" && next[0] != '>' && next[0] != '/' && next[0] != '-' && next[0] != '_' && !unicode.IsSpace(rune(next[0])) {
			continue
		}
		end := strings.IndexByte(s, '>')
		if end < 0 {
			return len(text)
		}
		tag := strings.Fields(strings.TrimSuffix(s[1:end], "/"))
		if len(tag) == 0 {
			return len(text)
		}
		if strings.HasSuffix(s[:end], "/") {
			return len(text) - len(s) + end + 1
		}
		closing := "</" + tag[0] + ">"
		if i := strings.Index(s[end+1:], closing); i >= 0 {
			return len(text) - len(s) + end + 1 + i + len(closing)
		}
		return len(text)
	}
	return 0
}
