package pilotrun

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"aluna/minerva/experiments/e1/artifact"
)

// RunRootSchema is the schema of the immutable run-root descriptor.
const RunRootSchema = "lme-run-root/1"

type runDescriptor struct {
	Schema      string `json:"schema"`
	Mode        string `json:"mode"` // "dev" | "pilot"
	ManifestSHA string `json:"manifest_sha256"`
	Ledger      string `json:"ledger"`
}

func (e *Env) mode() string {
	if e.Dev {
		return "dev"
	}
	return "pilot"
}

// bindRunRoot makes the run root belong to exactly one execution manifest and mode, and
// serializes launchers on it: the first launch writes RUN-<mode>.json atomically, any later one
// must present the same manifest and ledger or is refused (a revised manifest needs a new root),
// and a second concurrent launcher fails on the lock. It returns the unlock function.
func (e *Env) bindRunRoot() (func(), error) {
	if e.RunRoot == "" {
		return nil, errors.New("no run root")
	}
	if err := os.MkdirAll(e.RunRoot, 0o755); err != nil {
		return nil, err
	}
	lk, err := os.OpenFile(filepath.Join(e.RunRoot, "LAUNCH.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lk.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lk.Close()
		return nil, fmt.Errorf("pilotrun: run root %s is held by another launcher", e.RunRoot)
	}
	unlock := func() { syscall.Flock(int(lk.Fd()), syscall.LOCK_UN); lk.Close() }
	ledger, err := canonPath(e.Ledger.Path)
	if err != nil {
		unlock()
		return nil, err
	}
	want := runDescriptor{Schema: RunRootSchema, Mode: e.mode(), ManifestSHA: e.ManifestSHA, Ledger: ledger}
	other := "dev"
	if e.Dev {
		other = "pilot"
	}
	if _, err := os.Stat(filepath.Join(e.RunRoot, "RUN-"+other+".json")); err == nil {
		unlock()
		return nil, fmt.Errorf("pilotrun: run root %s is already bound in %s mode; a %s launch needs a new run root", e.RunRoot, other, e.mode())
	} else if !os.IsNotExist(err) {
		unlock()
		return nil, err
	}
	path := filepath.Join(e.RunRoot, "RUN-"+e.mode()+".json")
	b, err := os.ReadFile(path)
	switch {
	case os.IsNotExist(err):
		out, _ := json.MarshalIndent(want, "", " ")
		if err := artifact.WriteFileSync(path, append(out, '\n')); err != nil {
			unlock()
			return nil, err
		}
	case err != nil:
		unlock()
		return nil, err
	default:
		var have runDescriptor
		if json.Unmarshal(b, &have) != nil || have != want {
			unlock()
			return nil, fmt.Errorf("pilotrun: run root %s is bound to another manifest, mode or ledger (use a new run root for a revised manifest)", e.RunRoot)
		}
	}
	return unlock, nil
}
