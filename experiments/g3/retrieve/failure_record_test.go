package retrieve_test

import (
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
)

func TestFailureRecordIsDurableAndDistinctFromUnrun(t *testing.T) {
	root := t.TempDir()
	f := retrieve.RetrievalFailure{TaskID: "raw/q001", Question: "q001", Code: ident.CodeRetrievalFailed, Route: "search"}
	if err := retrieve.SaveFailure(root, f); err != nil {
		t.Fatal(err)
	}
	if err := retrieve.SaveFailure(root, f); err == nil {
		t.Error("failure overwritten")
	}
	got, err := retrieve.LoadFailure(root, "raw/q001")
	if err != nil || got != f {
		t.Fatalf("got %+v, %v", got, err)
	}
	if s, err := retrieve.StateOf(root, "raw/q001"); err != nil || s != retrieve.TaskFailed {
		t.Errorf("state %s %v", s, err)
	}
	if s, err := retrieve.StateOf(root, "raw/q002"); err != nil || s != retrieve.TaskUnrun {
		t.Errorf("state %s %v", s, err)
	}
}
