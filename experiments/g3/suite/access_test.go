package suite_test

import (
	"context"
	"os/exec"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/g3/g3fx"
	"github.com/YegorMy/minerva/experiments/g3/question"
)

const suitePkg = "github.com/YegorMy/minerva/experiments/g3/suite"

func TestG02RetrievalSideNeverImportsGold(t *testing.T) {
	for _, pkg := range []string{"g3/question", "g3/store", "g3/retrieve", "evalkit/ident"} {
		out, err := exec.Command("go", "list", "-deps", "github.com/YegorMy/minerva/experiments/"+pkg).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", pkg, err, out)
		}
		for _, dep := range strings.Fields(string(out)) {
			if dep == suitePkg {
				t.Fatalf("%s imports the Gold package", pkg)
			}
		}
	}
	out, err := exec.Command("go", "list", "-deps", "github.com/YegorMy/minerva/experiments/cli/g3").CombinedOutput()
	if err != nil || !strings.Contains(string(out), suitePkg) {
		t.Fatalf("composition root must read both sides: %v", err)
	}
}

func TestG02QuestionsCarryNoGoldCategoryOrOrder(t *testing.T) {
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Conversations: convs})
	l, err := open(fx, "cal", fx.FreezeSHA)
	if err != nil {
		t.Fatal(err)
	}
	if n := reflect.TypeOf(question.Question{}).NumField(); n != 2 {
		t.Fatalf("Question has %d fields", n)
	}
	id := regexp.MustCompile(`^q[0-9]{3}$`)
	qs := l.Questions()
	dump := ""
	for _, q := range qs {
		if !id.MatchString(string(q.ID)) {
			t.Fatalf("opaque id %q", q.ID)
		}
		dump += string(q.ID) + q.Query
	}
	for _, leak := range []string{g3fx.SentinelGold, g3fx.SentinelCase, "user_fact", "aggregation", "absent", "update", "-Q-", "answerable"} {
		if strings.Contains(dump, leak) {
			t.Fatalf("questions leak %q", leak)
		}
	}
	// ids are not the suite order (category-sorted): at least one question moved
	moved := false
	for i, it := range l.Items() {
		if l.Mapping().OpaqueOf[it.QID] != qs[i].ID {
			moved = true
		}
	}
	if !moved {
		t.Fatal("opaque order mirrors suite order")
	}
	// gold stays reachable only through the suite side
	hit := false
	for _, q := range qs {
		g, ok := l.Gold(q.ID)
		if !ok || g.ID != q.ID {
			t.Fatalf("gold %v %+v", ok, g)
		}
		hit = hit || strings.Contains(strings.Join(g.Prohibited, " "), g3fx.SentinelGold)
	}
	if !hit {
		t.Fatal("gold lost its content")
	}
	_ = context.Background
}
