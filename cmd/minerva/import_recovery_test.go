package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/adapters/claude"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

func TestImportRecoverCLIUsesCompletedReplayAndPreservesSource(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	data := filepath.Join(dir, "store")
	input := filepath.Join(dir, "session.jsonl")
	raw := fmt.Sprintf(`{"uuid":"u1","sessionId":"recovery-session","type":"user","timestamp":%q,"message":{"role":"user","content":"SYNTHETIC_RECOVERY_TEXT"}}`+"\n", time.Now().UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(input, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	snap, clean, err := source.Capture(ctx, input, "claude")
	if err != nil {
		t.Fatal(err)
	}
	defer clean()
	manifest, err := source.Inspect(ctx, claude.New(), snap)
	if err != nil {
		t.Fatal(err)
	}
	st, err := openExtractStore(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	broken, err := st.BeginImport(ctx, cliAuth, "recovery", "claude", "test", snap.Fingerprint+";adapter="+manifest.Version, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.FinishImport(ctx, cliAuth, broken, "recovery", "failed", 1); err != nil {
		t.Fatal(err)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	do := func(args ...string) []byte {
		t.Helper()
		var out, stderr bytes.Buffer
		if err := execute(append([]string{"--data", data}, args...), &out, &stderr); err != nil {
			t.Fatal(err, out.String())
		}
		if strings.Contains(out.String(), "SYNTHETIC_RECOVERY_TEXT") {
			t.Fatal("receipt exposed source")
		}
		return out.Bytes()
	}
	var completed model.ImportReceipt
	if err = json.Unmarshal(do("import", "--provider", "claude", "--origin", "test", "--space", "recovery", "--path", input, "--progress", "never"), &completed); err != nil || completed.Status != "completed" {
		t.Fatalf("replay %+v %v", completed, err)
	}
	for i := 0; i < 2; i++ {
		var r model.ImportRecoveryReceipt
		if err = json.Unmarshal(do("import", "recover", "--space", "recovery", "--run", broken, "--completed-run", completed.RunID), &r); err != nil || r.RunID != broken || r.CompletedRunID != completed.RunID || r.Newly != (i == 0) {
			t.Fatalf("recovery %+v %v", r, err)
		}
	}
	st, err = openExtractStore(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scan, err := st.ScanProbes(ctx, cliAuth, "recovery", model.ProbeScanLimits{})
	if err != nil || !scan.Complete || len(scan.Probes) != 1 {
		t.Fatalf("scan %+v %v", scan, err)
	}
	for _, p := range scan.Probes {
		if p.Status != model.ReadOK {
			t.Fatalf("recovered source still blocked %+v", p)
		}
	}
}

func TestImportRecoverInvalidFlagsDoNotOpenStore(t *testing.T) {
	for _, args := range [][]string{{}, {"--space", "s"}, {"--space", "s", "--run", "r"}, {"--space", "s", "--run", "r", "--completed-run", "r"}, {"--space", "s", "--run", "r", "--completed-run", "p", "--force"}} {
		data := filepath.Join(t.TempDir(), "must-not-exist")
		var out, stderr bytes.Buffer
		if err := execute(append([]string{"--data", data, "import", "recover"}, args...), &out, &stderr); err == nil {
			t.Fatal("accepted invalid recovery", args)
		}
		if _, err := os.Stat(data); !os.IsNotExist(err) {
			t.Fatal("invalid recovery created store")
		}
	}
}
