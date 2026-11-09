package pilotrun

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestV2RejectsJournalWithoutIdentity(t *testing.T) {
	f := newV2Fix(t, 0)
	if _, err := f.v.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(filepath.Join(f.e.judgeDir(), journalName))
	if err != nil {
		t.Fatal(err)
	}
	var missing []byte
	for _, line := range bytes.Split(bytes.TrimSpace(old), []byte{'\n'}) {
		var rec map[string]json.RawMessage
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		delete(rec, "identity")
		line, err = json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		missing = append(missing, append(line, '\n')...)
	}
	if err := os.WriteFile(filepath.Join(f.v.dir(), journalName), missing, 0600); err != nil {
		t.Fatal(err)
	}
	f.v.Backend = nil
	rep, reportErr := f.v.BuildReport()
	f.v.Backend = f.be
	resumed, runErr := f.v.Run(context.Background())
	if reportErr == nil {
		t.Errorf("identity-free v1 evidence scored as v2: correct=%d parsed=%d ledger=%d journal=%d", rep.New.Correct, rep.New.Parsed, rep.Accounting.V2Calls, rep.Accounting.V2JournalCalls)
	}
	if runErr == nil {
		t.Errorf("identity-free journal accepted by resume: %+v backend calls=%d", resumed, f.be.Calls())
	}
}
