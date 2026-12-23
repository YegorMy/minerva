package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/internal/ownersocket"
	"github.com/YegorMy/minerva/model"
)

// --- retrieval checks ---

func (r *initRun) cli(args ...string) (string, error) {
	var out bytes.Buffer
	err := execute(args, &out, io.Discard)
	return out.String(), err
}

// smokeDemo runs the real rerank-v1 path on a one-off database made from the synthetic demo.
func (r *initRun) smokeDemo(ctx context.Context) (string, error) {
	db := filepath.Join(r.tmp, "demo-store")
	steps := [][]string{
		{"import", "--provider", "claude", "--path", filepath.Join(r.tmp, "testdata", "demo"), "--origin", "init-demo", "--space", "demo", "--progress", "never"},
		{"evidence", "build", "--space", "demo", "--embedding-config", r.embedPath, "--progress", "never"},
	}
	for _, s := range steps {
		if _, err := r.cli(append([]string{"--data", db}, s...)...); err != nil {
			return "", fmt.Errorf("demo %s failed: %v", s[0], err)
		}
	}
	raw, err := r.cli("--data", db, "evidence", "search", "--space", "demo", "--query", "local project note", "--embedding-config", r.embedPath, "--rerank-config", r.rerankPath, "--max-items", "3")
	if err != nil {
		return "", fmt.Errorf("demo search failed: %v", err)
	}
	if err := searchOK(raw); err != nil {
		return "", fmt.Errorf("demo search: %v; check the two models on port %d (see install/INSTALL.md)", err, r.port)
	}
	return "rerank ok on a throwaway synthetic database", nil
}

// searchOK accepts only matches with a working reranker; it reports codes, never text.
func searchOK(raw string) error {
	var res searchOutput
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		return errors.New("unreadable result")
	}
	if res.Coverage.Rerank == nil {
		return fmt.Errorf("status=%s without reranker coverage", res.Status)
	}
	if res.Status != "matches" || len(res.Hits) == 0 || res.Coverage.Rerank.Status != "ok" {
		return fmt.Errorf("status=%s rerank=%s %s", res.Status, res.Coverage.Rerank.Status, res.Coverage.Rerank.Detail)
	}
	return nil
}

// --- owner ---

// readOwnerJob loads the arguments of an existing job of this label, so reinstalling keeps
// them, and fixes the space: an explicit --space must match the job, otherwise the job's
// space is used, otherwise "personal".
func (r *initRun) readOwnerJob() error {
	explicit, jobSpace := r.o.spaceSet, ""
	raw, err := os.ReadFile(r.agentPlist(r.label))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		if jobSpace, err = r.parseOwnerJob(raw); err != nil {
			return err
		}
	}
	switch {
	case explicit && jobSpace != "" && r.space != jobSpace:
		return fmt.Errorf("%s already runs space %s; repeat without --space, or boot it out and remove %s to change it", r.label, jobSpace, r.agentPlist(r.label))
	case !explicit && jobSpace != "":
		r.space = jobSpace
	case !explicit:
		r.space = "personal"
	}
	return nil
}

// parseOwnerJob fills r.extra from the plist's ProgramArguments and returns its --space.
func (r *initRun) parseOwnerJob(raw []byte) (space string, err error) {
	var args []string
	d := xml.NewDecoder(bytes.NewReader(raw))
	for inArgs := false; ; {
		tok, err := d.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "string" && inArgs {
				var s string
				_ = d.DecodeElement(&s, &t)
				args = append(args, s)
			}
			if t.Name.Local == "key" {
				var k string
				_ = d.DecodeElement(&k, &t)
				inArgs = k == "ProgramArguments"
			}
		case xml.EndElement:
			if t.Name.Local == "array" {
				inArgs = false
			}
		}
	}
	if len(args) < 4 || args[0] != r.binary || args[1] != "--data" || args[2] != r.data || args[3] != "owner" {
		return "", fmt.Errorf("%s already runs another store or binary; choose another --label, or boot it out and remove %s", r.label, r.agentPlist(r.label))
	}
	for i := 4; i < len(args); i++ {
		switch args[i] {
		case "--time-zone":
			i++ // follows the Mac's zone, as the installer sets it
		case "--embedding-config", "--rerank-config":
			// The installer sets both; a job pointing elsewhere is not overwritten.
			own := filepath.Join(r.prefix, map[string]string{"--embedding-config": "embedding.json", "--rerank-config": "rerank.json"}[args[i]])
			if i++; i >= len(args) || args[i] != own {
				return "", fmt.Errorf("%s uses its own %s; remove that argument from the job or choose another --label", r.label, args[i-1])
			}
		case "--space":
			if i+1 < len(args) {
				space = args[i+1]
			}
			r.extra = append(r.extra, args[i])
		default:
			r.extra = append(r.extra, args[i])
		}
	}
	return space, nil
}

func (r *initRun) polling() bool {
	for _, a := range r.extra {
		if a == "--claude-root" || a == "--codex-root" || a == "--aluna-root" {
			return true
		}
	}
	return false
}

// prepareIndexes publishes missing indexes of an existing, idle store with the standard
// incremental build. A live owner or a polling job owns that work; it is only asked
// whether the space has sources, so verifyOwner can word an unindexed result.
func (r *initRun) prepareIndexes(ctx context.Context) error {
	r.sources = sourcesNone
	if _, err := os.Stat(filepath.Join(r.data, "minerva.db")); err != nil || r.polling() {
		return nil
	}
	live, err := ownersocket.Locate(r.data)
	if err != nil {
		return err
	}
	svc, err := minerva.OpenReadOnly(ctx, r.data)
	if err != nil {
		if live != "" {
			r.sources = sourcesHeldByOwner
			return nil
		}
		return errors.New("cannot open the existing store to prepare indexes; close the program that holds it and repeat")
	}
	auth := model.Auth{Principal: "local-owner", Owner: true}
	has, err := svc.HasEvidenceSources(ctx, auth, r.space)
	stale := false
	for _, kind := range []model.GenerationKind{model.GenerationLexical, model.GenerationVector} {
		if _, aerr := svc.ActiveEvidenceGeneration(ctx, auth, r.space, kind); errors.Is(aerr, model.ErrNotFound) {
			stale = true
		}
	}
	svc.Close()
	if err != nil || !has {
		return err
	}
	r.sources = sourcesIndexed
	if !stale {
		return nil
	}
	r.say("building search indexes for space %s (embeddings run locally)", r.space)
	if _, err := r.cli("--data", r.data, "evidence", "build", "--space", r.space, "--incremental", "--embedding-config", r.embedPath, "--progress", "never"); err != nil {
		return fmt.Errorf("index build failed: %v", err)
	}
	return nil
}

func (r *initRun) installOwner(ctx context.Context) error {
	args := []string{"--prefix", r.prefix, "--data", r.data, "--label", r.label, "--port", fmt.Sprint(r.port), "--binary", r.self}
	for _, a := range r.extra {
		args = append(args, "--owner-arg", a)
	}
	var buf bytes.Buffer
	cmd := exec.CommandContext(ctx, "/bin/bash", append([]string{filepath.Join(r.tmp, "install", "install.sh")}, args...)...)
	cmd.Stdout, cmd.Stderr = io.Discard, &buf
	if err := cmd.Run(); err != nil {
		// Only the installer's own refusal lines are shown; other output may carry paths or tokens.
		msg := "the installer stopped"
		for _, line := range strings.Split(buf.String(), "\n") {
			if m, ok := strings.CutPrefix(line, "minerva install:"); ok {
				msg = strings.TrimSpace(m)
			}
		}
		return fmt.Errorf("owner install failed: %s. Your store is kept as it is. After that, repeat the same init command, with the same flags and --data", msg)
	}
	return nil
}

// verifyOwner connects with both explicit profiles (the owner compares their hashes) and
// searches the memory without printing any result. Success on the memory is claimed only
// for matches with hits and a working reranker.
func (r *initRun) verifyOwner(ctx context.Context) (string, error) {
	o := commandOptions{embeddingConfig: filepath.Join(r.prefix, "embedding.json"), rerankConfig: filepath.Join(r.prefix, "rerank.json"), timeout: time.Minute}
	client, err := connectOwner(ctx, r.data, o)
	if err != nil {
		return "", fmt.Errorf("the running owner does not use these profiles (%v); stop your own owner (launchctl bootout gui/%d/%s) and repeat with the same --data", err, os.Getuid(), r.label)
	}
	if client == nil {
		return "", errors.New("the owner is not reachable on its socket; inspect " + filepath.Join(r.prefix, "owner.log"))
	}
	defer client.Close()
	params, _ := json.Marshal(evidenceSearchParams{SearchEvidenceRequest: model.SearchEvidenceRequest{SpaceID: r.space, Query: "memory", MaxItems: 1}})
	res := client.read(ctx, readRequest{ID: 1, Method: "evidence.search", Params: params})
	if res.Error != "" {
		return "", errors.New("owner search failed: " + res.Error)
	}
	raw, _ := json.Marshal(res.Result)
	var s searchOutput
	if json.Unmarshal(raw, &s) != nil {
		return "", errors.New("owner search returned an unreadable result")
	}
	rr := s.Coverage.Rerank
	switch {
	case rr == nil:
		return "", fmt.Errorf("search on your memory returned no reranker coverage (status=%s)", s.Status)
	case rr.Status == "ok" && s.Status == "matches" && len(s.Hits) > 0:
		return "checked on your memory: search answered with a working reranker", nil
	case rr.Status == "ok":
		return fmt.Sprintf("not checked on your memory: the search of space %s returned no hits (status=%s); the demo check passed", r.space, s.Status), nil
	case noIndexYet(s, r.polling()):
		return r.notIndexed()
	}
	hint := ""
	if rr.Detail == "reranker_unconfigured" {
		hint = "; the owner was not given the reranker: stop your own owner (launchctl bootout gui/" + fmt.Sprint(os.Getuid()) + "/" + r.label + ") and repeat"
	}
	var routes []string
	for _, route := range s.Coverage.Routes {
		routes = append(routes, route.Name+"="+route.Status+"/"+route.Detail)
	}
	return "", fmt.Errorf("search on your memory is not working: status=%s rerank=%s %s routes [%s]%s", s.Status, rr.Status, rr.Detail, strings.Join(routes, " "), hint)
}

// noIndexYet is the honest answer of a space without any published index: both candidate
// routes have no generation. A polling owner publishes them one after the other, so for it
// one missing generation is still the first build.
func noIndexYet(s searchOutput, polling bool) bool {
	empty := 0
	for _, route := range s.Coverage.Routes {
		if route.Name == "lexical" || route.Name == "vector" {
			switch {
			case route.Status == "unavailable" && route.Detail == "no_generation":
				empty++
			case !polling || route.Status != "ok":
				return false
			}
		}
	}
	return s.Coverage.Rerank.Detail == "candidate_route_unavailable" && (empty == 2 || polling && empty == 1)
}

func (r *initRun) notIndexed() (string, error) {
	switch {
	case r.polling():
		return fmt.Sprintf("waiting for the owner to publish the first index of space %s (it polls); not checked on your memory, the demo check passed. Repeat init after the first index", r.space), nil
	case r.sources == sourcesNone:
		return fmt.Sprintf("checked on the demo; space %s has no search index yet (nothing imported). Repeat init after importing history", r.space), nil
	case r.sources == sourcesHeldByOwner:
		return fmt.Sprintf("checked on the demo; space %s has no search index on the running owner, which holds the store. If the space has imported data, stop your own owner (launchctl bootout gui/%d/%s) and repeat init with the same --data to build the indexes", r.space, os.Getuid(), r.label), nil
	}
	return "", fmt.Errorf("indexes of space %s were built but the owner does not see them; inspect %s", r.space, filepath.Join(r.prefix, "owner.log"))
}
