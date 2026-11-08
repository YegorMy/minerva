package runner

import (
	"errors"
	"unicode/utf8"
)

// ErrStrictJSON is returned by ValidateStrictJSON. Its text never names members or quotes input.
var ErrStrictJSON = errors.New("runner: not strict JSON")

// ValidateStrictJSON checks that b is exactly one JSON value, framed only by JSON whitespace
// (SP, HT, LF, CR), nested at most maxDepth levels, with no duplicate decoded member names at
// any depth, no invalid UTF-8 and no unpaired UTF-16 surrogate escape. Run it BEFORE any typed
// decode or normalisation, because encoding/json silently accepts duplicates (last wins) and
// replaces invalid UTF-8 and lone surrogates with U+FFFD. Valid surrogate pairs, escaped
// member names, equal names in different objects and a literal U+FFFD are accepted.
func ValidateStrictJSON(b []byte, maxDepth int) error {
	p := &strictParser{b: b, max: maxDepth}
	p.ws()
	if p.value(0) != nil {
		return ErrStrictJSON
	}
	p.ws()
	if p.i != len(p.b) {
		return ErrStrictJSON
	}
	return nil
}

type strictParser struct {
	b   []byte
	i   int
	max int
}

func (p *strictParser) ws() {
	for p.i < len(p.b) {
		switch p.b[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			return
		}
	}
}

func (p *strictParser) value(depth int) error {
	if p.i >= len(p.b) {
		return ErrStrictJSON
	}
	switch c := p.b[p.i]; {
	case c == '{':
		return p.object(depth + 1)
	case c == '[':
		return p.array(depth + 1)
	case c == '"':
		_, err := p.str()
		return err
	case c == '-' || (c >= '0' && c <= '9'):
		return p.number()
	default:
		for _, lit := range []string{"true", "false", "null"} {
			if len(p.b)-p.i >= len(lit) && string(p.b[p.i:p.i+len(lit)]) == lit {
				p.i += len(lit)
				return nil
			}
		}
		return ErrStrictJSON
	}
}

func (p *strictParser) object(depth int) error {
	if depth > p.max {
		return ErrStrictJSON
	}
	p.i++
	p.ws()
	if p.i < len(p.b) && p.b[p.i] == '}' {
		p.i++
		return nil
	}
	seen := map[string]struct{}{}
	for {
		p.ws()
		if p.i >= len(p.b) || p.b[p.i] != '"' {
			return ErrStrictJSON
		}
		k, err := p.str()
		if err != nil {
			return err
		}
		if _, dup := seen[k]; dup {
			return ErrStrictJSON
		}
		seen[k] = struct{}{}
		p.ws()
		if p.i >= len(p.b) || p.b[p.i] != ':' {
			return ErrStrictJSON
		}
		p.i++
		p.ws()
		if err := p.value(depth); err != nil {
			return err
		}
		p.ws()
		if p.i >= len(p.b) {
			return ErrStrictJSON
		}
		switch p.b[p.i] {
		case ',':
			p.i++
		case '}':
			p.i++
			return nil
		default:
			return ErrStrictJSON
		}
	}
}

func (p *strictParser) array(depth int) error {
	if depth > p.max {
		return ErrStrictJSON
	}
	p.i++
	p.ws()
	if p.i < len(p.b) && p.b[p.i] == ']' {
		p.i++
		return nil
	}
	for {
		p.ws()
		if err := p.value(depth); err != nil {
			return err
		}
		p.ws()
		if p.i >= len(p.b) {
			return ErrStrictJSON
		}
		switch p.b[p.i] {
		case ',':
			p.i++
		case ']':
			p.i++
			return nil
		default:
			return ErrStrictJSON
		}
	}
}

func hex4(b []byte) (rune, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var r rune
	for _, c := range b[:4] {
		switch {
		case c >= '0' && c <= '9':
			r = r<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			r = r<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	return r, true
}

// str parses a string at p.i (an opening quote) and returns its decoded value.
func (p *strictParser) str() (string, error) {
	p.i++
	var out []byte
	for p.i < len(p.b) {
		c := p.b[p.i]
		switch {
		case c == '"':
			p.i++
			return string(out), nil
		case c < 0x20:
			return "", ErrStrictJSON
		case c == '\\':
			p.i++
			if p.i >= len(p.b) {
				return "", ErrStrictJSON
			}
			e := p.b[p.i]
			p.i++
			switch e {
			case '"', '\\', '/':
				out = append(out, e)
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'u':
				r, ok := hex4(p.b[p.i:])
				if !ok {
					return "", ErrStrictJSON
				}
				p.i += 4
				switch {
				case r >= 0xDC00 && r <= 0xDFFF:
					return "", ErrStrictJSON
				case r >= 0xD800 && r <= 0xDBFF:
					if len(p.b)-p.i < 6 || p.b[p.i] != '\\' || p.b[p.i+1] != 'u' {
						return "", ErrStrictJSON
					}
					lo, ok := hex4(p.b[p.i+2:])
					if !ok || lo < 0xDC00 || lo > 0xDFFF {
						return "", ErrStrictJSON
					}
					p.i += 6
					r = 0x10000 + (r-0xD800)<<10 + (lo - 0xDC00)
				}
				out = utf8.AppendRune(out, r)
			default:
				return "", ErrStrictJSON
			}
		case c < utf8.RuneSelf:
			out = append(out, c)
			p.i++
		default:
			r, n := utf8.DecodeRune(p.b[p.i:])
			if r == utf8.RuneError && n <= 1 {
				return "", ErrStrictJSON
			}
			out = append(out, p.b[p.i:p.i+n]...)
			p.i += n
		}
	}
	return "", ErrStrictJSON
}

func (p *strictParser) digits() bool {
	s := p.i
	for p.i < len(p.b) && p.b[p.i] >= '0' && p.b[p.i] <= '9' {
		p.i++
	}
	return p.i > s
}

func (p *strictParser) number() error {
	if p.b[p.i] == '-' {
		p.i++
	}
	if p.i >= len(p.b) {
		return ErrStrictJSON
	}
	if p.b[p.i] == '0' {
		p.i++
	} else if !p.digits() {
		return ErrStrictJSON
	}
	if p.i < len(p.b) && p.b[p.i] == '.' {
		p.i++
		if !p.digits() {
			return ErrStrictJSON
		}
	}
	if p.i < len(p.b) && (p.b[p.i] == 'e' || p.b[p.i] == 'E') {
		p.i++
		if p.i < len(p.b) && (p.b[p.i] == '+' || p.b[p.i] == '-') {
			p.i++
		}
		if !p.digits() {
			return ErrStrictJSON
		}
	}
	return nil
}
