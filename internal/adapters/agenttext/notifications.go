package agenttext

import (
	"encoding/xml"
	"regexp"
	"strings"
)

var boardLine = regexp.MustCompile(`^agent-board: T[0-9]{4,}\.M[0-9]{3,} for you \([^\r\n]+\)$`)

type noticeRange struct{ start, end int }

// Board deliveries appear in both providers. Claude also journals peer messages. Cut a complete
// envelope on line boundaries. Leave quoted examples and adjacent prose intact.
func notificationRanges(text, provider string) []noticeRange {
	peer := provider == "claude" && strings.Contains(text, "<teammate-message ")
	if !peer && !strings.Contains(text, "agent-board:") {
		return nil
	}
	const closeTag = "</teammate-message>"
	var notices []noticeRange
	var fence string
	offset, peerStart, peerDepth := 0, 0, 0
	for raw := range strings.SplitAfterSeq(text, "\n") {
		start := offset
		offset += len(raw)
		line := strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r")
		if fencedLine(line, &fence) {
			continue
		}
		if peerDepth > 0 && line == closeTag {
			peerDepth--
			if peerDepth == 0 {
				notices = append(notices, noticeRange{peerStart, offset})
			}
			continue
		}
		if peer && strings.HasPrefix(line, "<teammate-message ") {
			rest, ok := afterPeerHeader(line)
			if ok && rest == "" {
				if peerDepth == 0 {
					peerStart = start
				}
				peerDepth++
				continue
			}
			if peerDepth == 0 && ok && strings.HasSuffix(rest, closeTag) && strings.Count(rest, closeTag) == 1 {
				notices = append(notices, noticeRange{start, offset})
			}
			continue
		}
		if peerDepth == 0 && boardLine.MatchString(line) {
			notices = append(notices, noticeRange{start, offset})
		}
	}
	return notices
}

// Parse only the header. The message payload may contain arbitrary prose or code.
func afterPeerHeader(line string) (string, bool) {
	d := xml.NewDecoder(strings.NewReader(line))
	tok, err := d.Token()
	open, ok := tok.(xml.StartElement)
	if err != nil || !ok || open.Name.Local != "teammate-message" {
		return "", false
	}
	for _, a := range open.Attr {
		if a.Name.Space == "" && a.Name.Local == "teammate_id" && a.Value != "" && !strings.HasSuffix(line[:d.InputOffset()], "/>") {
			return line[d.InputOffset():], true
		}
	}
	return "", false
}

func fencedLine(line string, fence *string) bool {
	s := strings.TrimLeft(line, " ")
	if len(line)-len(s) <= 3 && len(s) >= 3 && (s[0] == '`' || s[0] == '~') {
		i := 1
		for i < len(s) && s[i] == s[0] {
			i++
		}
		if i >= 3 {
			if *fence == "" {
				*fence = s[:i]
				return true
			}
			if strings.HasPrefix(s[:i], *fence) && strings.TrimSpace(s[i:]) == "" {
				*fence = ""
				return true
			}
		}
	}
	return *fence != ""
}
