package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// probe reports whether a server answers on the port and which pinned models it does not serve.
func (r *initRun) probe(ctx context.Context) (bool, []initModel, error) {
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}
	get := func(path string, v any) error {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, r.base()+path, nil)
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return errors.New("unexpected status")
		}
		return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(v)
	}
	var api struct {
		Info struct{ Title, Version string }
	}
	if err := get("/openapi.json", &api); err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) {
			return false, r.models, nil
		}
		return false, nil, fmt.Errorf("127.0.0.1:%d answers but is not oMLX %s; stop that program or pass another --port", r.port, r.omlxVersion)
	}
	if api.Info.Title != "oMLX API" || api.Info.Version != r.omlxVersion {
		return false, nil, fmt.Errorf("127.0.0.1:%d serves %s %s, not oMLX %s; use another --port for the pinned version (see install/INSTALL.md)", r.port, api.Info.Title, api.Info.Version, r.omlxVersion)
	}
	var list struct{ Data []struct{ ID string } }
	if err := get("/v1/models", &list); err != nil {
		return false, nil, fmt.Errorf("oMLX on port %d does not list its models", r.port)
	}
	var missing []initModel
	for _, m := range r.models {
		found := false
		for _, d := range list.Data {
			found = found || d.ID == m.id
		}
		if !found {
			missing = append(missing, m)
		}
	}
	return true, missing, nil
}

func (r *initRun) ensureOMLX(ctx context.Context) (string, error) {
	up, missing, err := r.probe(ctx)
	if err != nil {
		return "", err
	}
	if up && len(missing) == 0 {
		return "reused: already serving both models", nil
	}
	hf, omlx, err := r.tools(ctx, len(missing) > 0, !up)
	if err != nil {
		return "", err
	}
	for _, m := range missing {
		r.say("downloading %s (resumes an incomplete directory)", m.id)
		if err := r.run(ctx, "model download "+m.id, hf, "download", m.repo, "--revision", m.rev, "--local-dir", filepath.Join(r.modelDir, m.id)); err != nil {
			return "", err
		}
	}
	if up {
		_, missing, err = r.probe(ctx)
		if err != nil {
			return "", err
		}
		if len(missing) > 0 {
			action := "add " + r.modelDir + " to that server's model directories and restart it, then repeat this command"
			if _, err := os.Stat(r.agentPlist(omlxLabel)); err == nil {
				action = fmt.Sprintf("run launchctl kickstart -k gui/%d/%s so it rescans %s, then repeat this command", os.Getuid(), omlxLabel, r.modelDir)
			}
			return "", fmt.Errorf("the oMLX on port %d does not serve %s; this command does not touch a server you run: %s", r.port, missing[0].id, action)
		}
		return "reused: models downloaded and served", nil
	}
	if err := r.startOMLX(ctx, omlx); err != nil {
		return "", err
	}
	return "started: LaunchAgent " + omlxLabel, nil
}

// tools finds hf and omlx in PATH or the minerva-tools environment and creates that
// environment (python3.12 venv, as in INSTALL.md) when a needed one is missing.
func (r *initRun) tools(ctx context.Context, needHF, needOMLX bool) (hf, omlx string, err error) {
	venv := filepath.Join(r.home, ".local", "share", "minerva-tools", "venv")
	find := func(name string) string {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
		p := filepath.Join(venv, "bin", name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
		return ""
	}
	hf, omlx = find("hf"), find("omlx")
	if (needHF && hf == "") || (needOMLX && omlx == "") {
		py, err := exec.LookPath("python3.12")
		if err != nil {
			return "", "", errors.New("hf/omlx not found and python3.12 is missing; run brew install python@3.12 or install them as in install/INSTALL.md")
		}
		r.say("creating the Python environment %s", venv)
		if err := r.run(ctx, "creating the Python environment", py, "-m", "venv", venv); err != nil {
			return "", "", err
		}
		spec := "omlx @ git+https://github.com/jundot/omlx.git@v" + r.omlxVersion
		if err := r.run(ctx, "installing oMLX and huggingface_hub", filepath.Join(venv, "bin", "python"), "-m", "pip", "install", spec, "huggingface_hub"); err != nil {
			return "", "", err
		}
		hf, omlx = find("hf"), find("omlx")
	}
	if (needHF && hf == "") || (needOMLX && omlx == "") {
		return "", "", errors.New("hf or omlx is still missing after installation; see install/INSTALL.md")
	}
	return hf, omlx, nil
}

func (r *initRun) agentPlist(label string) string {
	return filepath.Join(r.home, "Library", "LaunchAgents", label+".plist")
}

// startOMLX runs a local oMLX as its own user LaunchAgent. A differing job is never replaced.
func (r *initRun) startOMLX(ctx context.Context, omlx string) error {
	args := []string{omlx, "serve", "--model-dir", r.modelDir, "--host", "127.0.0.1", "--port", fmt.Sprint(r.port)}
	want := plistXML(omlxLabel, filepath.Join(r.prefix, "omlx.log"), args)
	path := r.agentPlist(omlxLabel)
	switch have, err := os.ReadFile(path); {
	case err == nil && !bytes.Equal(have, want):
		return fmt.Errorf("LaunchAgent %s exists with other settings; run launchctl bootout gui/%d/%s, remove %s and repeat this command", omlxLabel, os.Getuid(), omlxLabel, path)
	case err != nil && !os.IsNotExist(err):
		return err
	case err != nil:
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err := os.MkdirAll(r.prefix, 0700); err != nil {
			return err
		}
		if err := os.WriteFile(path, want, 0600); err != nil {
			return err
		}
	}
	if !r.loaded(ctx, omlxLabel) {
		if err := r.run(ctx, "starting oMLX", "launchctl", "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), path); err != nil {
			return err
		}
	}
	for i := 0; i < 90; i++ {
		if up, missing, err := r.probe(ctx); err == nil && up {
			if len(missing) > 0 {
				return fmt.Errorf("local oMLX does not serve %s; inspect %s", missing[0].id, filepath.Join(r.prefix, "omlx.log"))
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("oMLX did not become ready; inspect %s", filepath.Join(r.prefix, "omlx.log"))
}

func plistXML(label, log string, args []string) []byte {
	esc := func(s string) string {
		var b bytes.Buffer
		_ = xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	var b bytes.Buffer
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<plist version=\"1.0\"><dict>\n")
	fmt.Fprintf(&b, "<key>Label</key><string>%s</string>\n<key>ProgramArguments</key><array>", esc(label))
	for _, a := range args {
		fmt.Fprintf(&b, "<string>%s</string>", esc(a))
	}
	fmt.Fprintf(&b, "</array>\n<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>\n<key>StandardErrorPath</key><string>%[1]s</string><key>StandardOutPath</key><string>%[1]s</string>\n</dict></plist>\n", esc(log))
	return b.Bytes()
}
