// Package extractcfg parses and validates extract-config/1, the pinned inputs of an
// extraction job (RFC-014 P2.4a). Reading files is the CLI boundary: Parse gets the file
// reader and the runner-profile resolver through Env, so it opens nothing by itself. The
// identity of the result is Config.ID(), never a hash of the config file.
package extractcfg

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/extraction/segment"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/morpheus"
	"github.com/YegorMy/minerva/runner"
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

type rawLimits struct {
	MaxInputBytes   *int    `json:"max_input_bytes"`
	MaxOutputBytes  *int    `json:"max_output_bytes"`
	MaxOutputTokens *int    `json:"max_output_tokens"`
	MaxTotalTokens  *int64  `json:"max_total_tokens"`
	MaxCost         *string `json:"max_cost"`
}

type rawBudget struct {
	Mode               string `json:"mode"`
	MaxCallsPerWork    *int   `json:"max_calls_per_work"`
	MaxUnknownAttempts *int64 `json:"max_unknown_attempts"`
}

type rawConfig struct {
	Version           string          `json:"version"`
	RunnerConfig      string          `json:"runner_config"`
	PromptFile        string          `json:"prompt_file"`
	SchemaFile        string          `json:"schema_file"`
	OutputSchemaVer   string          `json:"output_schema_ver"`
	SegmentBytes      *int            `json:"segment_bytes"`
	SegmentationSpec  string          `json:"segmentation_spec"`
	WireFormat        string          `json:"wire_format"`
	VisibleParts      string          `json:"visible_parts"`
	MappingVersion    string          `json:"mapping_version"`
	ResolverVersion   string          `json:"resolver_version"`
	ApplyPolicy       string          `json:"apply_policy"`
	TimePolicy        string          `json:"time_policy"`
	TimeZone          string          `json:"time_zone"`
	TimeBindingSHA256 string          `json:"time_binding_sha256"`
	SourceNamespace   string          `json:"source_namespace"`
	Limits            *rawLimits      `json:"limits"`
	Budget            *rawBudget      `json:"budget"`
	Freeze            json.RawMessage `json:"freeze"`
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("extract config: "+format+": %w", append(a, model.ErrInvalid)...)
}

func unsupported(format string, a ...any) error {
	return model.Reasoned(fmt.Errorf("extract config: "+format+": %w", append(a, model.ErrInvalid)...), model.ReasonUnsupportedMode)
}

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func shaHex(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// pinned returns the value of an optional version field: absent selects the implementation's
// version, anything else must equal it (no other version is supported).
func pinned(name, got, want string) (string, error) {
	if got == "" || got == want {
		return want, nil
	}
	return "", unsupported("%s %q is not supported by this build", name, got)
}

// Parse validates the document and reads the referenced files through env. Errors name the
// violated rule and never echo file contents.
func Parse(raw []byte, env Env) (Parsed, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return Parsed{}, invalid("must be one JSON object")
	}
	if runner.ValidateStrictJSON(raw, 16) != nil {
		return Parsed{}, invalid("not strict JSON (duplicate member, invalid UTF-8 or trailing data)")
	}
	var d rawConfig
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return Parsed{}, invalid("unknown field or wrong value type")
	}
	if _, err := dec.Token(); err != io.EOF {
		return Parsed{}, invalid("trailing data")
	}
	if d.Version != Version {
		return Parsed{}, invalid("version must be %s", Version)
	}
	for name, v := range map[string]string{"runner_config": d.RunnerConfig, "prompt_file": d.PromptFile, "schema_file": d.SchemaFile, "source_namespace": d.SourceNamespace} {
		if v == "" {
			return Parsed{}, invalid("%s is required", name)
		}
	}
	if d.SegmentBytes == nil || *d.SegmentBytes <= 0 {
		return Parsed{}, invalid("segment_bytes must be a positive integer")
	}
	if d.Limits == nil || d.Limits.MaxInputBytes == nil || d.Limits.MaxOutputBytes == nil || d.Limits.MaxOutputTokens == nil ||
		*d.Limits.MaxInputBytes <= 0 || *d.Limits.MaxOutputBytes <= 0 || *d.Limits.MaxOutputTokens <= 0 {
		return Parsed{}, invalid("limits need positive max_input_bytes, max_output_bytes and max_output_tokens")
	}
	if (d.Limits.MaxTotalTokens != nil && *d.Limits.MaxTotalTokens != 0) || (d.Limits.MaxCost != nil && *d.Limits.MaxCost != "") {
		return Parsed{}, unsupported("limits.max_total_tokens and limits.max_cost are not supported")
	}
	if d.Budget == nil || d.Budget.MaxCallsPerWork == nil || *d.Budget.MaxCallsPerWork <= 0 {
		return Parsed{}, invalid("budget needs mode and a positive max_calls_per_work")
	}
	if d.Budget.Mode != model.BudgetSubscription && d.Budget.Mode != model.BudgetMetered {
		return Parsed{}, invalid("budget.mode must be subscription or metered")
	}
	if d.Budget.MaxUnknownAttempts != nil && *d.Budget.MaxUnknownAttempts <= 0 {
		return Parsed{}, invalid("budget.max_unknown_attempts must be positive (omit it for unlimited)")
	}
	if d.TimeBindingSHA256 != "" && !hex64.MatchString(d.TimeBindingSHA256) {
		return Parsed{}, invalid("time_binding_sha256 must be a sha256")
	}
	if d.TimeZone != "" {
		if d.TimeZone == "Local" {
			return Parsed{}, invalid("time_zone must be an IANA name")
		}
		if _, err := time.LoadLocation(d.TimeZone); err != nil {
			return Parsed{}, invalid("time_zone is not a known IANA zone")
		}
	}
	var freeze json.RawMessage
	if len(d.Freeze) > 0 && string(d.Freeze) != "null" {
		if d.Freeze[0] != '{' {
			return Parsed{}, invalid("freeze must be a JSON object")
		}
		var c bytes.Buffer
		if err := json.Compact(&c, d.Freeze); err != nil {
			return Parsed{}, invalid("freeze is not valid JSON")
		}
		freeze = c.Bytes()
	}

	cfg := model.ExtractionConfig{Version: model.ConfigVersion, SegmentBytes: *d.SegmentBytes, SourceNamespace: d.SourceNamespace, TimeBindingSHA256: d.TimeBindingSHA256}
	var err error
	for _, f := range []struct {
		name, got, want string
		dst             *string
	}{
		{"output_schema_ver", d.OutputSchemaVer, extraction.OutputSchemaVersion, &cfg.OutputSchemaVer},
		{"segmentation_spec", d.SegmentationSpec, segment.SpecSHA256(), &cfg.SegmentationSpec},
		{"wire_format", d.WireFormat, model.WireFormatVersion, &cfg.WireFormat},
		{"visible_parts", d.VisibleParts, model.VisiblePartsVersion, &cfg.VisibleParts},
		{"mapping_version", d.MappingVersion, model.MappingVersion, &cfg.MappingVersion},
		{"resolver_version", d.ResolverVersion, model.ResolverVersion, &cfg.ResolverVersion},
		{"apply_policy", d.ApplyPolicy, model.ApplyPolicyVersion, &cfg.ApplyPolicy},
		{"time_policy", d.TimePolicy, model.TimePolicyVersion, &cfg.TimePolicy},
	} {
		if *f.dst, err = pinned(f.name, f.got, f.want); err != nil {
			return Parsed{}, err
		}
	}

	prompt, err := env.ReadFile(d.PromptFile)
	if err != nil {
		return Parsed{}, invalid("cannot read prompt_file")
	}
	if len(prompt) == 0 || !utf8.Valid(prompt) {
		return Parsed{}, invalid("prompt_file must be non-empty UTF-8 text")
	}
	schema, err := env.ReadFile(d.SchemaFile)
	if err != nil {
		return Parsed{}, invalid("cannot read schema_file")
	}
	cs, err := runner.CompileSchema(schema)
	if err != nil {
		return Parsed{}, invalid("schema_file is not a supported JSON schema")
	}
	prof, err := env.Profile(d.RunnerConfig)
	if err != nil {
		return Parsed{}, invalid("runner_config is unusable (%v)", err)
	}
	cfg.PromptSHA256 = shaHex(prompt)
	cfg.SchemaSHA256 = shaHex(cs.Canonical())
	cfg.RunnerProfile, cfg.RunnerProfileID = prof, model.RunnerProfileDigest(prof)
	if err := cfg.Validate(); err != nil {
		return Parsed{}, err
	}
	return Parsed{
		Config: cfg,
		Template: morpheus.RequestTemplate{Instructions: string(prompt), Schema: append([]byte(nil), schema...),
			Limits: runner.Limits{MaxInputBytes: *d.Limits.MaxInputBytes, MaxOutputBytes: *d.Limits.MaxOutputBytes, MaxOutputTokens: *d.Limits.MaxOutputTokens}},
		RunnerConfig: d.RunnerConfig,
		TimeZone:     d.TimeZone,
		Budget:       Budget{Mode: d.Budget.Mode, MaxCallsPerWork: *d.Budget.MaxCallsPerWork, MaxUnknownAttempts: d.Budget.MaxUnknownAttempts},
		Freeze:       freeze,
	}, nil
}
