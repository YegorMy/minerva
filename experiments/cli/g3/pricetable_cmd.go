package g3

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/judge"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/pricetable"
	"github.com/YegorMy/minerva/runner"
)

// maxOutputTokensDoc is the documented per-request output maximum of the pinned models.
const maxOutputTokensDoc = 128_000

func cmdPriceTable(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	_, rest, err := subcommand("price-table", args, "anthropic")
	if err != nil {
		return err
	}
	var profiles, models []string
	var out string
	var maxOut, maxIn int
	fs := flag.NewFlagSet("price-table anthropic", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Func("profile", "", func(v string) error { profiles = append(profiles, v); return nil })
	fs.Func("model", "", func(v string) error { models = append(models, v); return nil })
	fs.StringVar(&out, "out", "", "")
	fs.IntVar(&maxOut, "max-output-tokens", 0, "")
	fs.IntVar(&maxIn, "max-input-bytes", judge.MaxInputBytes, "")
	if err := fs.Parse(rest); err != nil {
		return fmt.Errorf("price-table anthropic: %v (try --help)", err)
	}
	switch {
	case fs.NArg() > 0:
		return errors.New("price-table anthropic: unexpected argument (try --help)")
	case out == "" || len(profiles) == 0:
		return errors.New("price-table anthropic: --profile, --model and --out are required (try --help)")
	case len(profiles) != len(models):
		return errors.New("price-table anthropic: every --profile needs its own --model, in the same order (try --help)")
	case maxIn <= 0 || maxOut < 0:
		return errors.New("price-table anthropic: --max-input-bytes must be positive and --max-output-tokens non-negative (try --help)")
	}
	if err := notExists(out); err != nil {
		return err
	}
	type entry struct {
		digest, model string
		raw           []byte
		prof          runner.Profile
		reserve       int64
	}
	var es []entry
	seen := map[string]bool{}
	for i, path := range profiles {
		pb, err := readLimited(path, maxSettingsBytes, "profile settings")
		if err != nil {
			return err
		}
		prof, err := profileFromSettings(pb)
		if err != nil {
			return fmt.Errorf("profile settings: %w", err)
		}
		m := models[i]
		switch {
		case prof.Kind != "anthropic":
			return errors.New("price-table anthropic: the profile is not an anthropic profile")
		case m != prof.Model:
			return errors.New("price-table anthropic: --model differs from the model of the profile")
		}
		if _, ok := pricetable.AnthropicPricing(m); !ok {
			return errors.New("price-table anthropic: the model has no pinned Anthropic pricing")
		}
		switch {
		case prof.MaxOutputTokens <= 0 || prof.MaxOutputTokens > maxOutputTokensDoc || maxOut > maxOutputTokensDoc:
			return errors.New("price-table anthropic: max output tokens above 128000 or not positive")
		case maxOut > prof.MaxOutputTokens:
			return errors.New("price-table anthropic: --max-output-tokens is above the max_output_tokens of the profile")
		case maxOut != 0 && maxOut != prof.MaxOutputTokens:
			return errors.New("price-table anthropic: --max-output-tokens must equal the profile's, or the table would not cover its calls")
		}
		digest := model.RunnerProfileDigest(prof)
		if seen[digest] {
			return errors.New("price-table anthropic: the same profile twice")
		}
		seen[digest] = true
		raw, err := pricetable.AnthropicEntryJSON(digest, m, int64(maxIn), int64(prof.MaxOutputTokens))
		if err != nil {
			return fmt.Errorf("price-table anthropic: %w", err)
		}
		es = append(es, entry{digest: digest, model: m, raw: raw, prof: prof})
	}
	sort.Slice(es, func(i, j int) bool { return es[i].digest < es[j].digest })
	parts := make([]string, len(es))
	for i, e := range es {
		parts[i] = string(e.raw)
	}
	doc := []byte(`{"version":"` + pricetable.Version2 + `","entries":[` + strings.Join(parts, ",") + "]}\n")
	// self-check: the file must parse, and price exactly the calls of each profile
	tb, err := pricetable.Parse(doc)
	if err != nil {
		return errors.New("price-table anthropic: the generated table does not parse")
	}
	res := make([]map[string]any, len(es))
	for i, e := range es {
		want, err := pricetable.HardReservePico(e.model, int64(e.prof.MaxOutputTokens))
		got, rerr := tb.Reserve(e.prof, runner.Request{Limits: runner.Limits{MaxOutputTokens: e.prof.MaxOutputTokens}})
		if err != nil || rerr != nil || got != want {
			return errors.New("price-table anthropic: the generated table has no matching reserve for the profile")
		}
		res[i] = map[string]any{"model": e.model, "reserve_pico": got}
	}
	if err := writeSealed(out, doc); err != nil {
		return err
	}
	return emit(stdout, map[string]any{"sha256": ident.HashBytes(doc), "price_table_id": tb.PriceTableID(), "entries": res})
}
