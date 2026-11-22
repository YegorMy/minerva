package sqlite

import (
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// The same finite vocabulary is used for duplicate detection and matching mentions.
func cardNameForms(name string) []string {
	folded := strings.ReplaceAll(cases.Fold().String(norm.NFKC.String(name)), "ё", "е")
	words := strings.FieldsFunc(folded, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) })
	if len(words) == 0 {
		return nil
	}
	key := strings.Join(words, " ")
	forms := []string{key}
	if len(words) != 1 || key == "павел" || key == "лев" {
		return forms
	}
	letters := []rune(key)
	for _, c := range letters {
		if c < 'а' || c > 'я' {
			return forms
		}
	}
	if len(letters) < 2 {
		return forms
	}
	stem := string(letters[:len(letters)-1])
	var endings []string
	switch last := letters[len(letters)-1]; last {
	case 'а':
		endings = []string{"ы", "е", "у", "ой"}
		if strings.ContainsRune("гкхжчшщ", letters[len(letters)-2]) {
			endings[0] = "и"
		}
		if strings.ContainsRune("жчшщ", letters[len(letters)-2]) {
			endings[3] = "ей"
		}
	case 'я':
		endings = []string{"и", "е", "ю", "ей"}
	case 'й', 'ь':
		endings = []string{"я", "ю", "ем", "е"}
	default:
		if !strings.ContainsRune("бвгджзклмнпрстфхцчшщ", last) {
			return forms
		}
		stem = key
		endings = []string{"а", "у", "ом", "е"}
	}
	for _, ending := range endings {
		forms = append(forms, stem+ending)
	}
	return forms
}

func cardAliasKeys(title string, aliases []string) []string {
	out := cardNameForms(title)
	for _, alias := range aliases {
		out = append(out, cardNameForms(alias)...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}
