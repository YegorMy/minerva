package segment

import "testing"

func TestSolVerifyRefusesNegativePartIndexWithoutPanic(t *testing.T) {
	parts := []Part{part("e1", 0, "user", "test")}
	r := mustBuild(t, parts, 1000)
	r.Segments[0].Events[0].PartPos = -1
	defer func() {
		if v := recover(); v != nil {
			t.Fatalf("Verify panicked on invalid PartPos: %v", v)
		}
	}()
	if err := Verify("ctx1", parts, r); err == nil {
		t.Fatal("negative PartPos accepted")
	}
}
