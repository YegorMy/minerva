package projection

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
)

const maxInputFile = 64 << 20

// Scope is a validated, sorted, duplicate-free list of conversation IDs.
type Scope struct {
	IDs    []string
	SHA256 string
}

// ScopeSHA is sha256 of the canonical scope bytes: sorted unique IDs, each followed by LF.
// For a canonical scope file this equals the file's own sha256.
func ScopeSHA(ids []string) string {
	h := sha256.New()
	for _, id := range ids {
		h.Write([]byte(id))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func readLimited(path string, code string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, refuse(code)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, refuse(code)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxInputFile+1))
	if err != nil || len(b) > maxInputFile {
		return nil, refuse(code)
	}
	return b, nil
}

// validID is the single conversation-ID rule shared by the scope reader, the scope generator and
// manifest validation: non-empty valid UTF-8 without any Unicode space or control character.
func validID(id string) bool {
	if id == "" || !utf8.ValidString(id) {
		return false
	}
	for _, r := range id {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// ReadScope reads a UTF-8 file with one conversation ID per LF-terminated line. Blank lines,
// CR, spaces/control characters inside an ID and duplicates are refused; order is irrelevant.
func ReadScope(path string) (Scope, error) {
	b, err := readLimited(path, "scope_unreadable")
	if err != nil {
		return Scope{}, err
	}
	if !utf8.Valid(b) {
		return Scope{}, refuse("scope_format")
	}
	text := strings.TrimSuffix(string(b), "\n")
	if text == "" {
		return Scope{}, refuse("scope_empty")
	}
	seen := map[string]bool{}
	var ids []string
	dup := false
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			return Scope{}, refuse("scope_format")
		}
		if !validID(line) {
			return Scope{}, refuse("scope_format")
		}
		if seen[line] {
			dup = true
		}
		seen[line] = true
		ids = append(ids, line)
	}
	if dup {
		return Scope{}, refuse("scope_duplicate")
	}
	sort.Strings(ids)
	return Scope{IDs: ids, SHA256: ScopeSHA(ids)}, nil
}

// BindingFor is the corpus time binding written into a projected store.
func BindingFor(provider, origin, zone string) model.TimeBinding {
	return model.TimeBinding{Version: model.TimeBindingVersion, Provider: provider, Origin: origin, ScopeKind: "corpus", ScopeID: "g3-projection", Zone: zone}
}

// Namespace is g3/<split>/<snap12>/<scope12>/<bind12>; it is computed before any ConfigID.
func Namespace(split, snapSHA, scopeSHA, bindingSHA string) string {
	short := func(s string) string {
		if len(s) > 12 {
			return s[:12]
		}
		return s
	}
	return "g3/" + split + "/" + short(snapSHA) + "/" + short(scopeSHA) + "/" + short(bindingSHA)
}
