package sqlite

import (
	"slices"
	"testing"
)

func TestCardAliasVocabulary(t *testing.T) {
	for name, form := range map[string]string{"Денис": "денису", "Тэд": "тэдом", "Андрей": "андрея", "Сергей": "сергею", "Игорь": "игорем", "Ольга": "ольги", "Маша": "машей", "Ваня": "ваней", "Серёжа": "сережа", "Ｍａｒｙ Ｊｏ": "mary jo"} {
		if !slices.Contains(cardNameForms(name), form) {
			t.Errorf("%s missing %s", name, form)
		}
	}
	if slices.Contains(cardNameForms("Денис"), "денисов") || slices.Contains(cardNameForms("Лев"), "лева") || !slices.Contains(cardAliasKeys("Лев", []string{"Льва"}), "льва") {
		t.Fatal("irregular alias or surname")
	}
}
