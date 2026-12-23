// Package retrieval builds and searches replaceable evidence projections.
// It uses public persistence contracts and never imports the root minerva package.
package retrieval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
	"github.com/kljensen/snowball/english"
	"github.com/kljensen/snowball/russian"
)

const maxChunkBytes = 64 << 10

// DefaultProjection pins every algorithm affecting lexical text or source bounds.
// Byte windows deliberately do not pretend to be semantic sentences.
func DefaultProjection() model.ProjectionProfile {
	p := model.ProjectionProfile{Name: "ru-en-source", Version: "2",
		Tokenizer:  "unicode-word-ident@1;unicode=" + unicode.Version,
		Normalizer: "nfc-lower@1;x-text=v0.39.0", Stemmers: []string{"snowball-ru@v0.10.0", "snowball-en@v0.10.0"},
		Chunker: "utf8-window@1", Params: model.ProjectionParams{MaxChunkBytes: 1024, OverlapBytes: 128, KeepIdentifiers: true, KeepNegation: true}}
	p.ID = model.ProjectionProfileID(p)
	return p
}

type Projector struct{ profile model.ProjectionProfile }

// NewProjector refuses profiles whose algorithm labels this binary cannot execute.
// Window sizes may vary, but they remain part of the content-addressed profile.
func NewProjector(p model.ProjectionProfile) (*Projector, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	want := DefaultProjection()
	if p.Name != want.Name || p.Version != want.Version || p.Tokenizer != want.Tokenizer || p.Normalizer != want.Normalizer || p.Chunker != want.Chunker || !reflect.DeepEqual(p.Stemmers, want.Stemmers) || !p.Params.KeepIdentifiers || !p.Params.KeepNegation {
		return nil, fmt.Errorf("unsupported projection algorithm: %w", model.ErrInvalid)
	}
	if p.Params.MaxChunkBytes < utf8.UTFMax || p.Params.MaxChunkBytes > maxChunkBytes {
		return nil, fmt.Errorf("unsupported chunk size: %w", model.ErrInvalid)
	}
	p.ID = model.ProjectionProfileID(p)
	p.Stemmers = append([]string(nil), p.Stemmers...)
	return &Projector{profile: p}, nil
}

func hashText(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func wordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '_' || r == '\''
}

// identifier conservatively preserves digit/underscore names, mixed alphabets
// and camelCase. Ordinary capitalization does not change a word into an ID.
func identifier(word string) bool {
	latin, cyrillic, lowerSeen := false, false, false
	for _, r := range word {
		if unicode.IsDigit(r) || r == '_' {
			return true
		}
		if unicode.IsLower(r) {
			lowerSeen = true
		}
		if unicode.IsUpper(r) && lowerSeen {
			return true
		}
		latin = latin || unicode.In(r, unicode.Latin)
		cyrillic = cyrillic || unicode.In(r, unicode.Cyrillic)
	}
	return latin && cyrillic
}

// Normalize is used unchanged for stored lexical text and lexical queries.
// No stop words are removed. Identifiers are single hex-encoded tokens, so FTS's
// underscore splitting cannot make API_07 accidentally match API_08.
func (p *Projector) Normalize(text string) (string, error) {
	if !utf8.ValidString(text) {
		return "", fmt.Errorf("invalid UTF-8 projection input: %w", model.ErrInvalid)
	}
	words := projectionWords(text)
	out := make([]string, 0, len(words))
	for _, word := range words {
		word = strings.Trim(word, "'")
		if word == "" {
			continue
		}
		id := identifier(word)
		word = strings.ToLower(word)
		if id {
			out = append(out, "ident"+hex.EncodeToString([]byte(word)))
			continue
		}
		ru, en := true, true
		for _, r := range word {
			ru = ru && (r >= 'а' && r <= 'я' || r == 'ё')
			en = en && (r >= 'a' && r <= 'z' || r == '\'')
		}
		// Keep negation and stop words verbatim; Snowball's false option stems
		// normal words but leaves its stop-word list untouched.
		switch {
		case ru:
			word = russian.Stem(word, false)
		case en:
			word = english.Stem(word, false)
		}
		if word != "" {
			out = append(out, word)
		}
	}
	return strings.Join(out, " "), nil
}

// evidenceLexicalQuery preserves term frequency for queries that fit the index.
func (p *Projector) evidenceLexicalQuery(text string) (string, error) {
	normalized, err := p.Normalize(text)
	if err != nil {
		return "", err
	}
	if len(normalized) <= storage.MaxLexicalQueryBytes && strings.Count(normalized, " ") < storage.MaxLexicalQueryTerms {
		return normalized, nil
	}
	seen := make(map[string]bool)
	kept := make([]string, 0, storage.MaxLexicalQueryTerms)
	remaining := storage.MaxLexicalQueryBytes
	for term := range strings.FieldsSeq(normalized) {
		if seen[term] || len(term) > remaining {
			continue
		}
		seen[term] = true
		kept = append(kept, term)
		remaining -= len(term) + 1 // Reserve the space before the next term.
		if len(kept) == storage.MaxLexicalQueryTerms {
			break
		}
	}
	return strings.Join(kept, " "), nil
}

// maxEventChunks bounds one event, counted across all its parts.
const maxEventChunks = 100000

// Chunk carries the original bytes only while a build is in progress. Only
// Document.LexicalText is persisted in the projection; Source is dense input.
type Chunk struct {
	Document model.IndexDocument
	Source   string
}

func (p *Projector) Chunks(ctx context.Context, source model.SourcePart) ([]Chunk, error) {
	if source.Oversized || source.Ref.EventID == "" || source.Ref.Revision <= 0 || source.Ref.Parts != len(source.Parts) {
		return nil, fmt.Errorf("invalid source batch item: %w", model.ErrInvalid)
	}
	chunks := []Chunk{}
	for partIndex, part := range source.Parts {
		if !model.IndexablePartKind(part.Kind) || part.Text == "" {
			continue
		}
		if !utf8.ValidString(part.Text) {
			return nil, fmt.Errorf("invalid source UTF-8: %w", model.ErrInvalid)
		}
		for start := 0; start < len(part.Text); {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			end := min(start+p.profile.Params.MaxChunkBytes, len(part.Text))
			for end < len(part.Text) && !utf8.RuneStart(part.Text[end]) {
				end--
			}
			original := part.Text[start:end]
			if strings.TrimSpace(original) != "" {
				if len(chunks) >= maxEventChunks {
					return nil, errOversized
				}
				lexical, err := p.Normalize(original)
				if err != nil {
					return nil, err
				}
				doc := model.IndexDocument{SourceSpans: []model.SpanRef{{EventID: source.Ref.EventID, Revision: source.Ref.Revision, PartIndex: partIndex, Start: start, End: end}},
					ProjectionProfileID: p.profile.ID, LexicalText: lexical, LexicalSHA256: hashText(lexical), SourceSHA256: hashText(original)}
				doc.ID = model.IndexDocumentID(doc)
				chunks = append(chunks, Chunk{Document: doc, Source: original})
			}
			if end == len(part.Text) {
				break
			}
			next := end - p.profile.Params.OverlapBytes
			for next < end && !utf8.RuneStart(part.Text[next]) {
				next++
			}
			if next <= start {
				next = end
			}
			start = next
		}
	}
	return chunks, nil
}
