package agenttext

import (
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestNormalizeMessageText(t *testing.T) {
	for _, tc := range []struct {
		name, role, reason, text, visible, excluded string
		meta                                        bool
	}{
		{name: "plain", role: "user", text: "synthetic é 🦊", visible: "synthetic é 🦊"},
		{name: "mixed wrapper", role: "user", text: "<system-reminder>synthetic runtime</system-reminder>\nsynthetic request", visible: "\nsynthetic request", excluded: "injected"},
		{name: "consecutive", role: "user", text: " <environment_context>x</environment_context>\n<permissions mode='x'>y</permissions>\nkeep", visible: "\nkeep", excluded: "injected"},
		{name: "agents instructions", role: "user", text: "# AGENTS.md instructions\n<INSTRUCTIONS>synthetic rules</INSTRUCTIONS>\nkeep", visible: "\nkeep", excluded: "injected"},
		{name: "unclosed runtime", role: "user", text: "<system-reminder>synthetic incomplete", excluded: "injected"},
		{name: "command", role: "user", text: "<local-command-stdout>synthetic</local-command-stdout>", excluded: "injected"},
		{name: "runtime metadata", role: "user", text: "synthetic metadata", meta: true, excluded: "meta"},
		{name: "subagent", role: "assistant", text: "synthetic child", reason: "subagent", excluded: "subagent"},
		{name: "analysis", role: "assistant", text: "synthetic private", reason: "analysis", excluded: "analysis"},
		{name: "trailing reminder", role: "user", text: "synthetic request\n<system-reminder>synthetic runtime</system-reminder>", visible: "synthetic request\n", excluded: "injected"},
		{name: "middle reminder", role: "user", text: "before <local-command-stdout>x</local-command-stdout> after", visible: "before  after", excluded: "injected"},
		{name: "unclosed not at start", role: "user", text: "synthetic request <system-reminder>incomplete", visible: "synthetic request <system-reminder>incomplete"},
		{name: "bash output", role: "user", text: "<bash-input>ls</bash-input>\n<bash-stdout>synthetic out</bash-stdout><bash-stderr></bash-stderr>", visible: "<bash-input>ls</bash-input>\n", excluded: "injected"},
		{name: "caveat line only", role: "user", text: "Caveat: synthetic runtime note\nreal request", visible: "\nreal request", excluded: "injected"},
		{name: "interrupt marker only", role: "user", text: "[Request interrupted by user]continue please", visible: "continue please", excluded: "injected"},
		{name: "caveat mid text is real", role: "user", text: "see Caveat: this is mine", visible: "see Caveat: this is mine"},
		{name: "ordinary XML", role: "user", text: "<skillful>synthetic request</skillful>", visible: "<skillful>synthetic request</skillful>"},
		{name: "assistant quote", role: "assistant", text: "<system-reminder>synthetic quoted example</system-reminder>", visible: "<system-reminder>synthetic quoted example</system-reminder>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts, c := Normalize("claude", []model.Part{{Kind: "text", Text: tc.text}}, tc.role, tc.reason, tc.meta)
			var all, visible strings.Builder
			for _, p := range parts {
				all.WriteString(p.Text)
				if p.Kind == "text" {
					visible.WriteString(p.Text)
				}
			}
			if all.String() != tc.text || visible.String() != tc.visible {
				t.Fatalf("source substrings: all=%q visible=%q", all.String(), visible.String())
			}
			bytes := c.Visible.Bytes
			for reason, n := range c.Excluded {
				if reason != tc.excluded || n.Bytes == 0 {
					t.Fatalf("unexpected coverage: %+v", c)
				}
				bytes += n.Bytes
			}
			if bytes != int64(len(tc.text)) || c.Visible.Bytes != int64(len(tc.visible)) {
				t.Fatalf("lost coverage: %+v", c)
			}
			if tc.excluded != "" && len(c.Excluded) == 0 {
				t.Fatal("missing exclusion reason")
			}
		})
	}
	parts, c := Normalize("claude", []model.Part{{Kind: "text", Text: "<INSTRUCTIONS>runtime</INSTRUCTIONS>"}, {Kind: "text", Text: "synthetic sibling"}, {Kind: "tool_result", Text: "synthetic tool"}}, "user", "", false)
	if len(parts) != 3 || parts[1].Kind != "text" || parts[1].Text != "synthetic sibling" || parts[2].Kind != "tool_result" || c.Visible.Bytes != int64(len("synthetic sibling")) {
		t.Fatalf("sibling block lost: %+v %+v", parts, c)
	}
}

func TestClaudeNotificationBoundaries(t *testing.T) {
	const board = "agent-board: T0042.M007 for you (synthetic subject)"
	const peer = "<teammate-message teammate_id=\"agent\" color=\"blue\">\nsynthetic body\n</teammate-message>"
	for _, tc := range []struct {
		name, input, want string
		pieces            int
	}{
		{"whole peer", peer, "", 1},
		{"nested peer", "<teammate-message teammate_id=\"outer\">\n" + peer + "\n</teammate-message>", "", 1},
		{"neighboring messages", "before\n" + peer + "\nafter", "before\nafter", 1},
		{"board in middle", "before\r\n" + board + "\r\nafter", "before\r\nafter", 1},
		{"two board lines", board + "\n" + board, "", 2},
		{"inline peer", "the agent sent " + peer, "the agent sent " + peer, 0},
		{"board suffix", board + " and I agree", board + " and I agree", 0},
		{"markdown quote", "> " + board, "> " + board, 0},
		{"code fence", "````text\n" + peer + "\n```\n" + board + "\n````", "````text\n" + peer + "\n```\n" + board + "\n````", 0},
		{"indented code", "    " + board, "    " + board, 0},
		{"tilde fence", "~~~\n" + board + "\n~~~", "~~~\n" + board + "\n~~~", 0},
		{"incomplete peer", "<teammate-message teammate_id=\"agent\">\nkeep", "<teammate-message teammate_id=\"agent\">\nkeep", 0},
		{"peer followed on same line", peer + " as above", peer + " as above", 0},
		{"quoted peer on one line", "<teammate-message>hi</teammate-message>", "<teammate-message>hi</teammate-message>", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, who := range []struct {
				provider, role string
				apply          bool
			}{{"claude", "user", true}, {"claude", "assistant", false}} {
				parts, c := Normalize(who.provider, []model.Part{{Kind: "text", Text: tc.input}}, who.role, "", false)
				var all, visible strings.Builder
				for _, p := range parts {
					all.WriteString(p.Text)
					if p.Kind == "text" {
						visible.WriteString(p.Text)
					}
				}
				want, pieces := tc.input, 0
				if who.apply {
					want, pieces = tc.want, tc.pieces
				}
				if all.String() != tc.input || visible.String() != want || c.Excluded["injected"].Parts != int64(pieces) || c.Visible.Bytes != int64(len(want)) {
					t.Fatalf("%s %s: parts=%+v coverage=%+v", who.provider, who.role, parts, c)
				}
			}
		})
	}
}

func TestCodexBoardNotifications(t *testing.T) {
	const peer = "<teammate-message teammate_id=\"reviewer\">hi</teammate-message>"
	const board = "agent-board: T0001.M001 for you (fixture)"
	input := peer + "\n" + board + "\nkeep"
	parts, c := Normalize("codex", []model.Part{{Kind: "text", Text: input}}, "user", "", false)
	if len(parts) != 3 || parts[0].Text != peer+"\n" || parts[1].Kind != "injected_text" || parts[1].Text != board+"\n" || parts[2].Text != "keep" || c.Excluded["injected"].Parts != 1 {
		t.Fatal(parts, c)
	}
}
