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
func Normalize(provider string, parts []model.Part, role, reason string, meta bool) ([]model.Part, model.TextCoverage) {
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
			for _, sg := range split(text, provider) {
				if sg.injected {
					add(sg.text, "injected")
				} else {
					add(sg.text, "")
				}
			}
			continue
		}
		add(text, "")
	}
	return out, c
}

type segment struct {
	text     string
	injected bool
}

// split cuts a user text block into exact substrings. Injected wrappers are
// recognized anywhere when closed; at the start of the block (only whitespace
// before) an unclosed wrapper and the marker lines also count. Whitespace
// before a leading excluded segment is excluded with it.
func split(text, provider string) []segment {
	var notices []noticeRange
	if provider == "claude" {
		notices = claudeNotices(text)
	}
	var out []segment
	cursor, i := 0, 0
	real := false
	for i < len(text) {
		// An older runtime wrapper can contain a whole notification.
		for len(notices) > 0 && notices[0].start < i {
			notices = notices[1:]
		}
		notice := len(notices) > 0 && notices[0].start == i
		n := 0
		if notice {
			n = notices[0].end - i
			notices = notices[1:]
		} else {
			c := text[i]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
				i++
				continue
			}
			if c == '<' || !real {
				n = injectedAt(text[i:], !real)
			}
		}
		if n == 0 {
			real = true
			i++
			continue
		}
		start := i
		if !real && !notice {
			start = cursor
		}
		if start > cursor {
			out = append(out, segment{text[cursor:start], false})
		}
		out = append(out, segment{text[start : i+n], true})
		cursor, i = i+n, i+n
	}
	if cursor < len(text) {
		out = append(out, segment{text[cursor:], false})
	}
	return out
}

// These are provider runtime prefixes, not a general XML or Markdown filter.
// An unclosed recognized block at the block start stays excluded; an unknown
// prefix stays visible. <bash-input> is deliberately not listed: the owner typed it.
func injectedAt(s string, leading bool) int {
	if leading {
		if strings.HasPrefix(s, "Caveat:") {
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				return i
			}
			return len(s)
		}
		if strings.HasPrefix(s, "[Request interrupted") {
			if i := strings.IndexAny(s, "]\n"); i >= 0 && s[i] == ']' {
				return i + 1
			} else if i >= 0 {
				return i
			}
			return len(s)
		}
		if strings.HasPrefix(s, "# AGENTS.md") {
			if end := strings.Index(s, "</INSTRUCTIONS>"); end >= 0 {
				return end + len("</INSTRUCTIONS>")
			}
			return len(s)
		}
	}
	unclosed := 0
	if leading {
		unclosed = len(s)
	}
	for _, prefix := range []string{"system-reminder", "command-", "local-command", "environment_context", "user_instructions", "user-prompt", "permissions", "turn_aborted", "INSTRUCTIONS", "collaboration_mode", "skill", "skills_instructions", "hook", "task-notification", "subagent", "bash-stdout", "bash-stderr"} {
		if !strings.HasPrefix(s, "<"+prefix) {
			continue
		}
		next := s[len(prefix)+1:]
		if !strings.HasSuffix(prefix, "-") && next != "" && next[0] != '>' && next[0] != '/' && next[0] != '-' && next[0] != '_' && !unicode.IsSpace(rune(next[0])) {
			continue
		}
		end := strings.IndexByte(s, '>')
		if end < 0 {
			return unclosed
		}
		tag := strings.Fields(strings.TrimSuffix(s[1:end], "/"))
		if len(tag) == 0 {
			return unclosed
		}
		if strings.HasSuffix(s[:end], "/") {
			return end + 1
		}
		closing := "</" + tag[0] + ">"
		if i := strings.Index(s[end+1:], closing); i >= 0 {
			return end + 1 + i + len(closing)
		}
		return unclosed
	}
	return 0
}
