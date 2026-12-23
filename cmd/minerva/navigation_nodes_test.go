package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
)

func TestNodeToolsCLIAndRPCMetadataParity(t *testing.T) {
	e := newEvEnv(t)
	ctx := context.Background()
	auth := model.Auth{Principal: "local-owner", Owner: true}
	svc, err := minerva.OpenReadOnly(ctx, e.data)
	if err != nil {
		t.Fatal(err)
	}
	p, err := svc.SearchSources(ctx, auth, model.SearchQuery{SpaceID: "personal", Text: "зимородок"})
	if err != nil || len(p.Results) != 1 {
		t.Fatal(p, err)
	}
	cid := p.Results[0].ConversationID
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	m := model.ProjectMap{Version: model.ProjectMapVersion, Projects: []model.Project{{ID: "birds", Label: "Birds", SourceIDs: []string{cid}}}}
	mapPath := toolRequest(t, e.dir, m)
	cases := []struct {
		command, method string
		params          any
	}{
		{"list", "node.list", model.NodeListRequest{SpaceID: "personal"}},
		{"open", "node.open", model.NodeOpenRequest{SpaceID: "personal", Node: model.NodeRef{Kind: "project", ProjectID: "birds"}}},
		{"open", "node.open", model.NodeOpenRequest{SpaceID: "personal", Node: model.NodeRef{Kind: "source", SourceID: cid}}},
	}
	before := storeBytes(t, e.data)
	var input, output bytes.Buffer
	var want []any
	for i, tc := range cases {
		raw, stderr, err := e.run("node", tc.command, "--request", toolRequest(t, e.dir, tc.params), "--project-map", mapPath)
		if err != nil || stderr != "" {
			t.Fatal(tc.method, err, stderr)
		}
		var reply struct{ Result any }
		if err := json.Unmarshal([]byte(raw), &reply); err != nil {
			t.Fatal(err)
		}
		want = append(want, reply.Result)
		params, _ := json.Marshal(tc.params)
		if err := encode(&input, readRequest{ID: int64(i + 1), Method: tc.method, Params: params}); err != nil {
			t.Fatal(err)
		}
	}
	if err := runServe(ctx, io.NopCloser(&input), &output, e.data, commandOptions{timeout: time.Second, projectMapPath: mapPath}, nil); err != nil {
		t.Fatal(err)
	}
	d := json.NewDecoder(&output)
	var ready any
	if err := d.Decode(&ready); err != nil {
		t.Fatal(err)
	}
	for i, tc := range cases {
		var reply struct {
			Result any
			Error  string
		}
		if err := d.Decode(&reply); err != nil || reply.Error != "" || !reflect.DeepEqual(reply.Result, want[i]) {
			t.Fatal(tc.method, reply, err)
		}
	}
	if bytes.Contains(output.Bytes(), []byte("вопрос про")) || bytes.Contains(output.Bytes(), []byte("ответ про")) || !reflect.DeepEqual(before, storeBytes(t, e.data)) {
		t.Fatal("node read revealed text or changed the store")
	}
	// A service owns its map snapshot; modifying the caller's slice cannot relabel it.
	svc, err = minerva.OpenReadRuntime(ctx, e.data, minerva.WithProjectMap(m))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	m.Projects[0].Label, m.Projects[0].SourceIDs[0] = "Changed", "missing"
	opened, err := svc.OpenNode(ctx, auth, model.NodeOpenRequest{SpaceID: "personal", Node: model.NodeRef{Kind: "project", ProjectID: "birds"}})
	if err != nil || opened.Node.Label != "Birds" || opened.Node.SourceCount != 1 {
		t.Fatal("map changed after runtime startup", opened, err)
	}
}

func TestNodeInvalidMapFailsBeforeOpeningStore(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad-map.json")
	if err := os.WriteFile(bad, []byte(`{"version":"PRIVATE_BAD_VERSION","projects":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "must-not-exist")
	request := toolRequest(t, dir, model.NodeListRequest{SpaceID: "personal"})
	var out, stderr bytes.Buffer
	err := execute([]string{"--data", data, "node", "list", "--request", request, "--project-map", bad}, &out, &stderr)
	if err == nil || bytes.Contains([]byte(err.Error()), []byte("PRIVATE")) {
		t.Fatal("bad map accepted or echoed", err)
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Fatal("bad map opened/created a store")
	}
}
