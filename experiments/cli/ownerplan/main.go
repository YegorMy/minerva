// A one-off, offline preparation tool for one provider/origin corpus of the owner store.
package ownerplan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/framing"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/extractcfg"
	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/extraction/segment"
	"github.com/YegorMy/minerva/internal/adapters/chatgpt"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/pricetable"
	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
	"github.com/YegorMy/minerva/source"
	"github.com/YegorMy/minerva/storage"
)

// RunCLI preserves the standalone command contract for the laboratory entry point.
func RunCLI(args []string, stdout, stderr io.Writer) int {
	if err := execute(args, stdout); err != nil {
		fmt.Fprintln(stderr, "owner-plan: preparation failed; check store/config paths and close its writer")
		fmt.Fprintln(stderr, "owner-plan: error:", err)
		return 1
	}
	return 0
}
func digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

type conversation struct {
	ID        string   `json:"id"`
	SourceSHA string   `json:"source_sha256"`
	Windows   int      `json:"windows"`
	TextBytes int      `json:"text_bytes"`
	WireBytes int      `json:"wire_bytes"`
	WindowSHA []string `json:"window_wire_sha256"`
}
type parallelEstimate struct {
	K          int     `json:"k"`
	ReserveUSD string  `json:"peak_open_reserve_usd"`
	Seconds    float64 `json:"model_only_eta_seconds"`
	Duration   string  `json:"model_only_eta"`
}
type plan struct {
	SkippedSources        []skippedSource    `json:"skipped_sources,omitempty"`
	Version               string             `json:"version"`
	ImportWarnings        map[string]int     `json:"import_warnings_by_code"`
	ImportWarningTotal    int                `json:"import_warning_total"`
	Store                 string             `json:"store"`
	ConfigID              string             `json:"extraction_config_id"`
	ProfileID             string             `json:"runner_profile_id"`
	PriceID               string             `json:"price_table_id"`
	BindingSHA            string             `json:"time_binding_sha256"`
	Pins                  map[string]string  `json:"input_sha256"`
	Conversations         []conversation     `json:"conversations"`
	Provider              string             `json:"provider"`
	Framing               string             `json:"framing"`
	Origin                string             `json:"origin"`
	ConversationCount     int                `json:"conversation_count"`
	VisibleBytes          int                `json:"visible_bytes"`
	EventTimePrecision    map[string]int     `json:"event_time_precision"` // instant/day/not_after/none; the manifest keeps no excluded-by-reason counts
	Windows               int                `json:"windows"`
	TextBytes             int                `json:"text_bytes"`
	WireBytes             int                `json:"input_wire_bytes"`
	EstimatedInputTokens  int64              `json:"heuristic_input_tokens"`
	EstimatedOutputTokens int64              `json:"heuristic_output_tokens"`
	EstimatedUSD          string             `json:"heuristic_usd"`
	ReservePerCallUSD     string             `json:"reserve_per_call_usd"`
	ReserveAllUSD         string             `json:"sum_worst_case_reserves_usd"`
	Parallel              []parallelEstimate `json:"parallel_estimates"`
	Assumptions           string             `json:"assumptions"`
}

type skippedSource struct {
	ID     string           `json:"conversation_id"`
	Status model.ReadStatus `json:"status"`
	Reason model.ReasonCode `json:"reason"`
}

func execute(args []string, out io.Writer) error {
	f := flag.NewFlagSet("minerva-lab owner plan", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	exportPath := f.String("export", "", "ChatGPT export path used for import; replays adapter for warning counts (required for provider chatgpt; ignored otherwise)")
	provider := f.String("provider", "chatgpt", "corpus provider to select")
	origin := f.String("origin", "chatgpt-web", "corpus origin to select")
	data := f.String("data", "", "existing idle store (required)")
	profilePath := f.String("runner-config", "", "pinned Luna high runner JSON (required; credentials never read)")
	pricePath := f.String("price-table", "", "pinned Luna price-table JSON (required)")
	promptPath := f.String("prompt", "", "P2 extraction prompt (required; same framing as devrun)")
	framingFlag := f.String("framing", "lme", "prompt framing: lme prepends the LongMemEval floating-clock text; none uses the prompt file as is (big owner import)")
	outPath := f.String("out", "", "NEW output directory for PLAN.json, scope.txt and extract-config.json (required)")
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(out, usageText)
		f.SetOutput(out)
		f.PrintDefaults()
		return nil
	} else if err != nil || f.NArg() != 0 {
		return model.ErrInvalid
	}
	if *provider == "" || *origin == "" {
		return model.ErrInvalid
	}
	chat := *provider == "chatgpt"
	for _, p := range []*string{data, exportPath, profilePath, pricePath, promptPath, outPath} {
		if *p == "" && (p != exportPath || chat) {
			return model.ErrInvalid
		}
		if *p == "" {
			continue
		}
		var err error
		*p, err = filepath.Abs(*p)
		if err != nil {
			return err
		}
	}
	if _, err := os.Lstat(*outPath); !os.IsNotExist(err) {
		return model.ErrInvalid
	}
	if info, err := os.Stat(filepath.Join(*data, "minerva.db")); err != nil || !info.Mode().IsRegular() {
		return model.ErrInvalid
	}
	rawProfile, err := os.ReadFile(*profilePath)
	if err != nil {
		return err
	}
	settings, err := runnerconfig.Parse(rawProfile)
	if err != nil {
		return err
	}
	if settings.Provider != runnerconfig.ProviderOpenAICompatible && settings.Provider != runnerconfig.ProviderOpenAIBatch {
		return model.ErrInvalid
	}
	backend, err := runnerconfig.New(settings, runnerconfig.Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return "offline-profile-only", true }})
	if err != nil {
		return err
	}
	profile := backend.Profile()
	if profile.Model != "gpt-6-luna" || profile.ReasoningEffort != "high" || profile.MaxOutputTokens != 16000 {
		return model.ErrInvalid
	}
	rawPrice, err := os.ReadFile(*pricePath)
	if err != nil {
		return err
	}
	prices, err := pricetable.Parse(rawPrice)
	if err != nil {
		return err
	}
	rawPrompt, err := os.ReadFile(*promptPath)
	if err != nil {
		return err
	}
	var instructions []byte
	switch *framingFlag {
	case "lme":
		instructions = []byte(framing.LME + "\n" + string(rawPrompt) + "\n" + extraction.QuoteRules)
	case "none":
		instructions = []byte(string(rawPrompt) + "\n" + extraction.QuoteRules)
	default:
		return model.ErrInvalid
	}
	schema := extraction.OutputSchema()
	limits := runner.Limits{MaxInputBytes: 24576, MaxOutputBytes: 1 << 20, MaxOutputTokens: 16000}
	reserve, err := prices.Reserve(profile, runner.Request{Limits: limits})
	if err != nil {
		return err
	}
	ctx := context.Background()
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	warnings := map[string]int{}
	if chat {
		if warnings, err = countWarnings(ctx, *exportPath); err != nil {
			return err
		}
	}
	scopeID := "owner-" + *provider
	blobs, err := blobfs.New(filepath.Join(*data, "blobs"))
	if err != nil {
		return err
	}
	st, err := sqlite.Open(ctx, *data, blobs)
	if err != nil {
		return err
	}
	defer st.Close()
	binding, err := st.PutTimeBinding(ctx, auth, "owner", model.TimeBinding{Version: model.TimeBindingVersion, Provider: *provider, Origin: *origin, ScopeKind: "corpus", ScopeID: scopeID, Zone: "Europe/Moscow"})
	if err != nil {
		return err
	}
	cfgDoc := map[string]any{"version": "extract-config/1", "runner_config": *profilePath, "prompt_file": filepath.Join(*outPath, "instructions.txt"), "schema_file": filepath.Join(*outPath, "schema.json"), "segment_bytes": 16000, "source_namespace": scopeID, "time_zone": "Europe/Moscow", "time_binding_sha256": binding, "limits": limits, "budget": map[string]any{"mode": "metered", "max_calls_per_work": 2}}
	cfgRaw, _ := json.MarshalIndent(cfgDoc, "", "  ")
	parsed, err := extractcfg.Parse(cfgRaw, extractcfg.Env{ReadFile: func(path string) ([]byte, error) {
		if path == filepath.Join(*outPath, "instructions.txt") {
			return instructions, nil
		}
		if path == filepath.Join(*outPath, "schema.json") {
			return schema, nil
		}
		return nil, model.ErrInvalid
	}, Profile: func(string) (runner.Profile, error) { return profile, nil }})
	if err != nil {
		return err
	}
	p := plan{Version: "owner-ingest-plan/1", Provider: *provider, Framing: *framingFlag, Origin: *origin, EventTimePrecision: map[string]int{}, Store: *data, ConfigID: parsed.Config.ID(), ProfileID: model.RunnerProfileDigest(profile), PriceID: prices.PriceTableID(), BindingSHA: binding, Pins: map[string]string{"runner_config": digest(rawProfile), "price_table": digest(rawPrice), "prompt": digest(rawPrompt), "instructions": digest(instructions), "schema": digest(schema)}, Assumptions: "Heuristic, not measured usage: ceil((window wire + instructions + schema +4096)/4) input tokens; 2000 output tokens/window, reasoning included; uncached price. ETA: ceil(windows/K)*29.4s, optimistic model-only estimate from dev mean; excludes wave-tail latency, rate limits, retries, import and index compute. Sum of worst-case reserves is not the required allocation. No live calls or allocation; only corpus time binding is written to the store."}
	p.ImportWarnings = warnings
	for code, n := range warnings {
		if !source.Informational(code) {
			p.ImportWarningTotal += n
		}
	}
	var scope []string
	var cost int64
	cursor := ""
	for {
		probes, next, err := st.ListConversationProbes(ctx, auth, "owner", cursor, 1000)
		if err != nil {
			return err
		}
		for _, probe := range probes {
			if probe.Provider != *provider || probe.Origin != *origin {
				continue
			}
			if probe.Status != model.ReadOK {
				p.SkippedSources = append(p.SkippedSources, skippedSource{probe.ConversationID, probe.Status, probe.Reason})
				continue
			}
			obs, err := st.ReadObservation(ctx, auth, "owner", probe.ConversationID)
			if err != nil {
				return err
			}
			m := obs.Manifest
			if obs.Status != model.ReadOK {
				p.SkippedSources = append(p.SkippedSources, skippedSource{probe.ConversationID, obs.Status, obs.Reason})
				continue
			}
			if m.TimeBindingSHA256 != binding {
				return model.ErrInvalid
			}
			c := conversation{ID: probe.ConversationID, SourceSHA: m.SourceDigest}
			events := map[string]model.ManifestEvent{}
			for _, ev := range m.Path {
				events[ev.EventID] = ev
				if ev.SourceTime == nil {
					p.EventTimePrecision["none"]++
				} else {
					p.EventTimePrecision[ev.SourceTime.Precision]++
				}
			}
			var parts []segment.Part
			if err := storage.WithSliceReader(ctx, st, auth, func(read storage.SliceReader) error {
				for _, mp := range m.Parts {
					ev := events[mp.EventID]
					text, err := read(model.WindowSlice{EventID: mp.EventID, Role: ev.Role, EventRevision: mp.Revision, PartIndex: mp.PartIndex, End: mp.TextBytes, PartSHA256: mp.TextSHA256})
					if err != nil {
						return err
					}
					parts = append(parts, segment.Part{EventID: mp.EventID, Revision: mp.Revision, PartIndex: mp.PartIndex, Role: ev.Role, Speaker: ev.Speaker, Time: model.WireEventTime(ev.OccurredAt, ev.SourceTime), Text: text})
					c.TextBytes += len(text)
				}
				return nil
			}); err != nil {
				return err
			}
			cut, err := segment.Build(m.ContextID, parts, 16000)
			if err != nil {
				return err
			}
			c.Windows = len(cut.Segments)
			for _, sg := range cut.Segments {
				if len(sg.Wire) > limits.MaxInputBytes {
					return model.ErrInvalid
				}
				c.WireBytes += len(sg.Wire)
				c.WindowSHA = append(c.WindowSHA, digest(sg.Wire))
				in := int64((len(sg.Wire) + len(instructions) + len(schema) + 4096 + 3) / 4)
				tokens, zero := int64(2000), int64(0)
				v, ok := prices.Cost(profile, runner.Usage{InputTokens: &in, OutputTokens: &tokens, CacheReadTokens: &zero, CacheWriteTokens: &zero, CacheWrite1hTokens: &zero})
				if !ok {
					return model.ErrInvalid
				}
				cost += v
				p.EstimatedInputTokens += in
				p.EstimatedOutputTokens += tokens
			}
			scope = append(scope, c.ID)
			p.Conversations = append(p.Conversations, c)
			p.Windows += c.Windows
			p.WireBytes += c.WireBytes
			p.TextBytes += c.TextBytes
		}
		if next == "" {
			break
		}
		cursor = next
	}
	p.ConversationCount, p.VisibleBytes = len(p.Conversations), p.TextBytes
	if p.Windows == 0 {
		return model.ErrInvalid
	}
	p.EstimatedUSD = rundb.USD(cost)
	p.ReservePerCallUSD = rundb.USD(reserve)
	p.ReserveAllUSD = rundb.USD(int64(p.Windows) * reserve)
	for _, k := range []int{1, 8, 16, 32} {
		seconds := float64((p.Windows+k-1)/k) * 29.4
		p.Parallel = append(p.Parallel, parallelEstimate{k, rundb.USD(int64(min(k, p.Windows)) * reserve), seconds, (time.Duration(seconds * float64(time.Second))).String()})
	}
	if err = st.Close(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err = os.Mkdir(*outPath, 0700); err != nil {
		return err
	}
	for name, body := range map[string][]byte{"PLAN.json": b, "scope.txt": []byte(strings.Join(scope, "\n") + "\n"), "extract-config.json": append(cfgRaw, '\n'), "instructions.txt": instructions, "schema.json": schema} {
		if err = os.WriteFile(filepath.Join(*outPath, name), body, 0600); err != nil {
			return err
		}
	}
	_, err = out.Write(b)
	return err
}

// Replay the same adapter: import_runs stores only a total, not diagnostic codes.
func countWarnings(ctx context.Context, path string) (map[string]int, error) {
	snap, cleanup, err := source.Capture(ctx, path, "chatgpt")
	if err != nil {
		return nil, err
	}
	defer cleanup()
	adapter := chatgpt.New()
	manifest, err := source.Inspect(ctx, adapter, snap)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, w := range manifest.Warnings {
		counts[w.Code]++
	}
	stream, err := adapter.Open(ctx, snap, source.Checkpoint{})
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	for {
		r, err := stream.Next(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if r.Warning != nil {
			counts[r.Warning.Code]++
		}
	}
	return counts, nil
}

// usageText is the --help text.
const usageText = `Usage: minerva-lab owner plan --data STORE [--provider chatgpt --origin chatgpt-web --export EXPORT] --runner-config FILE --price-table FILE --prompt FILE [--framing lme|none] --out NEW_DIR

Offline preparation of one provider/origin corpus (default chatgpt/chatgpt-web; ScopeID and source_namespace owner-<provider>): sets corpus time binding Europe/Moscow, counts exact segment.Build(16000) windows, writes private scope IDs and metadata only. No model calls, credentials, jobs, ledger or allocation. For provider chatgpt only, --export is required and its adapter is replayed to count warning codes; for other providers --export is optional and ignored (no warning counts). No records are reimported. Conversations of other providers/origins are skipped; unreadable conversations are excluded from scope with IDs/status/reason in skipped_sources. A plan with no readable nonempty windows is refused. Runner provider openai-compatible or openai-batch. Estimates use bytes/4 + framing4096 and 2000 output tokens/window; ETA uses dev mean29.4s and ideal K scaling, excludes indexing, retries, rate limits and wave-tail latency. Output files mode0600; directory0700. --help/-h have no side effects. Both stdout and PLAN.json contain metadata, never source text.

Example: minerva-lab owner plan --data ./store --export ./chatgpt-export --runner-config ./luna.json --price-table ./price.json --prompt ./p2.md --out ./plan`
