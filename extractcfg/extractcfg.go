// Package extractcfg parses and validates extract-config/1, the pinned inputs of an
// extraction job (RFC-014 P2.4a). Reading files is the CLI boundary: Parse gets the file
// reader and the runner-profile resolver through Env, so it opens nothing by itself. The
// identity of the result is Config.ID(), never a hash of the config file.
package extractcfg

import (
	"encoding/json"
	"errors"

	"aluna/minerva/model"
	"aluna/minerva/morpheus"
	"aluna/minerva/runner"
)

// Version is the document version.
const Version = "extract-config/1"

// Env is the file boundary.
type Env struct {
	// ReadFile reads a file named by the config (prompt_file, schema_file); the caller applies
	// base directory and size limits.
	ReadFile func(path string) ([]byte, error)
	// Profile resolves the runner profile of a runner settings file (runner_config).
	Profile func(runnerConfigPath string) (runner.Profile, error)
}

// Budget is the budget part of the config; caps come from CLI flags.
type Budget struct {
	Mode               string
	MaxCallsPerWork    int
	MaxUnknownAttempts *int64
}

// Parsed is the validated config.
type Parsed struct {
	Config       model.ExtractionConfig
	Template     morpheus.RequestTemplate
	RunnerConfig string // path as written in the config
	TimeZone     string // IANA name, "" when none
	Budget       Budget
	Freeze       json.RawMessage // declared metadata (compact JSON object), nil when absent
}

// Parse validates the document and reads the referenced files through env.
func Parse(raw []byte, env Env) (Parsed, error) {
	return Parsed{}, errors.New("extractcfg: not implemented")
}
