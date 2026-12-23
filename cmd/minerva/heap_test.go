package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
)

func TestHeapBuildAndStatusCLI(t *testing.T) {
	e := newEvEnv(t)
	out, _, err := e.run("heap", "status", "--space", "personal")
	if err != nil || !strings.Contains(out, `"status":"empty"`) {
		t.Fatal(out, err)
	}
	if _, _, err := e.run("heap", "build", "--space", "personal", "--progress", "never"); err == nil {
		t.Fatal("missing vector input")
	}
	var records []json.RawMessage
	for i := range 20 {
		s := strings.NewReplacer("conv-ev", fmt.Sprintf("heap-%02d", i), "вопрос про зимородок на реке", strings.Repeat("птица ", 9)+fmt.Sprint(i)).Replace(evConv)
		var group []json.RawMessage
		if err := json.Unmarshal([]byte(s), &group); err != nil {
			t.Fatal(err)
		}
		records = append(records, group...)
	}
	b, _ := json.Marshal(records)
	path := filepath.Join(e.dir, "heap", "conversations.json")
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.run("import", "--provider", "chatgpt", "--path", filepath.Dir(path), "--origin", "heap", "--space", "personal", "--progress", "never"); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int64
	server := embedServer(t, &hits)
	if _, _, err := e.run("evidence", "build", "--space", "personal", "--embedding-config", e.config(localCfg(server.URL)), "--progress", "never"); err != nil {
		t.Fatal(err)
	}
	before := hits.Load()
	out, progress, err := e.run("heap", "build", "--space", "personal", "--progress", "always")
	var receipt minerva.HeapBuildReceipt
	if err != nil || json.Unmarshal([]byte(out), &receipt) != nil || receipt.Vectors != 20 || receipt.Short != 22 || hits.Load() != before {
		t.Fatal(receipt, err)
	}
	for _, phase := range []string{"export", "v2", "knn", "leiden", "stage", "labels", "publish"} {
		if _, ok := receipt.Seconds[phase]; !ok || !strings.Contains(progress, phase) {
			t.Fatal("missing phase", phase)
		}
	}
	files := storeBytes(t, e.data)
	out, stderr, err := e.run("heap", "status", "--space", "personal")
	var status model.HeapStatus
	if err != nil || json.Unmarshal([]byte(out), &status) != nil || status.Status != "ready" || status.LabelVersion == "" || status.Generation != receipt.Generation || status.Vector != 20 || status.Attached != 20 || status.Unassigned != 2 || stderr != "" {
		t.Fatal(status, err)
	}
	zero := 0
	var browse struct{ Result model.HeapPage }
	for _, q := range []struct {
		verb string
		req  model.HeapBrowseRequest
	}{
		{"list", model.HeapBrowseRequest{SpaceID: "personal", Level: 4}},
		{"open", model.HeapBrowseRequest{SpaceID: "personal", Level: 1, Node: &zero, Limit: 2}},
	} {
		out, _, err = e.run("heap", "node", q.verb, "--request", toolRequest(t, e.dir, q.req))
		if err != nil || json.Unmarshal([]byte(out), &browse) != nil || browse.Result.Generation != receipt.Generation {
			t.Fatal(out, err)
		}
	}
	if len(browse.Result.Examples) == 0 {
		t.Fatal("missing original example")
	}
	ref := browse.Result.Examples[0].Ref
	out, _, err = e.run("heap", "path", "--request", toolRequest(t, e.dir, model.HeapPathRequest{SpaceID: "personal", Source: ref}))
	var pathResult struct{ Result model.HeapPath }
	if err != nil || json.Unmarshal([]byte(out), &pathResult) != nil || len(pathResult.Result.Nodes) != 4 {
		t.Fatal(out, err)
	}
	if !reflect.DeepEqual(files, storeBytes(t, e.data)) {
		t.Fatal("status wrote to store")
	}
}
