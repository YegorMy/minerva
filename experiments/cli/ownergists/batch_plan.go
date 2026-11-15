package ownergists

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/internal/storage/sqlite"
	"aluna/minerva/model"
	"aluna/minerva/runner"
	runnerconfig "aluna/minerva/runner/config"
	"aluna/minerva/runner/openaicompat"
	"aluna/minerva/storage"
)

const batchPlanVersion = "owner-gists-batch/1"
const shardByteLimit = 16 << 20 // Upload holds one shard and its multipart copy.

var errGroupSize = fmt.Errorf("gist input bound: %w", model.ErrInvalid)

// Parent jobs establish authorization/configuration, not work membership: two
// jobs can install different windows of the same config (hivedocs A/B).
type parentManifest struct {
	Jobs                            []string
	Windows, Conversations, Beliefs int
}

type batchPlan struct {
	Version, Data, RunnerFile, PriceFile string
	ID, GroupsSHA                        ident.SHA256
	Profile                              runner.Profile
	PriceID                              string
	Parents                              parentManifest
	Configs                              []string
	Groups, Windows, Conversations       int
	Beliefs, Singletons, FactsOmitted    int
	InputBytes, JSONLBytes               int64
	EstimatedPico, Reserve, CapPico      int64
}

func (p batchPlan) scope() string { return "owner-gists-batch:" + string(p.ID) }
func (p batchPlan) ensure(db *rundb.DB) error {
	_, err := db.EnsureStandaloneRun(rundb.RunSpec{Scope: p.scope(), Kind: "owner-gists-batch", PlanSHA: p.ID, StageCapPico: p.CapPico, CallsCap: p.Groups, Billing: rundb.BillingMetered, MaxAttempts: 1, Extra: string(p.GroupsSHA)})
	return err
}
func batchClient(path string, live bool) (*openaicompat.BatchClient, error) {
	s, err := runnerconfig.Read(path)
	if err != nil || s.Provider != runnerconfig.ProviderOpenAIBatch || s.Model != "gpt-6-luna" || s.ReasoningEffort != "high" || s.MaxOutputTokens != limits.MaxOutputTokens {
		return nil, model.ErrInvalid
	}
	opts := runnerconfig.Options{AllowHosted: true}
	if !live {
		opts.LookupEnv = func(string) (string, bool) { return "offline-profile-only", true }
	}
	b, err := runnerconfig.New(s, opts)
	if err != nil {
		return nil, err
	}
	return b.(*openaicompat.BatchClient), nil
}

const gistTables = `
CREATE TABLE gist_group(ord INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, body TEXT NOT NULL);
CREATE TABLE gist_shard(id TEXT PRIMARY KEY, binding TEXT NOT NULL, input_sha TEXT NOT NULL,
 file_id TEXT NOT NULL DEFAULT '', create_intent INTEGER NOT NULL DEFAULT 0,
 remote_id TEXT NOT NULL DEFAULT '', remote_json TEXT NOT NULL DEFAULT '', collected INTEGER NOT NULL DEFAULT 0);
CREATE TABLE gist_shard_group(shard_id TEXT NOT NULL REFERENCES gist_shard(id), ord INTEGER NOT NULL,
 group_ord INTEGER NOT NULL UNIQUE REFERENCES gist_group(ord), PRIMARY KEY(shard_id,ord));
CREATE TABLE gist_result(attempt_id TEXT PRIMARY KEY, line_sha TEXT NOT NULL);
CREATE TABLE gist_applied(group_ord INTEGER PRIMARY KEY REFERENCES gist_group(ord), node_json TEXT NOT NULL);`

func installedWorks(ctx context.Context, meta *sql.DB, configs []string) ([]model.WorkRecord, int, error) {
	args := []any{"owner", auth.Principal}
	for _, c := range configs {
		args = append(args, c)
	}
	where := ` FROM extraction_window_install i JOIN extraction_work w ON w.work_key=i.work_key
 AND w.current_epoch=i.epoch AND w.config_id=i.config_id AND w.conversation_id=i.conversation_id
 WHERE i.space_id=? AND i.principal=? AND w.space_id=i.space_id AND w.principal=i.principal
 AND i.complete=1 AND i.config_id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(configs)), ",") + `)`
	rows, err := meta.QueryContext(ctx, `SELECT w.work_key,w.space_id,w.principal,w.conversation_id,w.window_key,w.config_id,w.ordinal,w.current_epoch,w.state,w.reason,w.set_id`+where+` ORDER BY w.conversation_id,w.config_id,w.ordinal,w.work_key`, args...)
	if err != nil {
		return nil, 0, err
	}
	var out []model.WorkRecord
	for rows.Next() {
		var w model.WorkRecord
		if err = rows.Scan(&w.WorkKey, &w.SpaceID, &w.Principal, &w.ConversationID, &w.WindowKey, &w.ConfigID, &w.Ordinal, &w.CurrentEpoch, &w.State, &w.Reason, &w.SetID); err != nil {
			break
		}
		out = append(out, w)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return nil, 0, err
	}
	var beliefs int
	// Ownership rows, not task/job membership, define the complete fact inventory.
	whereOwned := strings.Replace(where, " WHERE", " JOIN extraction_owned o ON o.work_key=w.work_key AND o.epoch=w.current_epoch WHERE", 1)
	err = meta.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT DISTINCT o.ref_id,o.ref_revision`+whereOwned+`)`, args...).Scan(&beliefs)
	return out, beliefs, err
}

func prepareBatch(ctx context.Context, data, dir, parentsFile, runnerFile, priceFile string, capPico int64) (batchPlan, error) {
	p := batchPlan{Version: batchPlanVersion, Data: data, RunnerFile: runnerFile, PriceFile: priceFile, CapPico: capPico}
	if capPico <= 0 {
		return p, model.ErrInvalid
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		return p, model.ErrConflict
	}
	raw, err := os.ReadFile(parentsFile)
	if err != nil {
		return p, err
	}
	if json.Unmarshal(raw, &p.Parents) != nil || len(p.Parents.Jobs) == 0 || p.Parents.Windows < 1 || p.Parents.Conversations < 1 || p.Parents.Beliefs < 0 {
		return p, model.ErrInvalid
	}
	client, err := batchClient(runnerFile, false)
	if err != nil {
		return p, err
	}
	p.Profile = client.Profile()
	prices, err := readPrices(priceFile)
	if err != nil {
		return p, err
	}
	p.PriceID = prices.PriceTableID()
	p.Reserve, err = prices.Reserve(p.Profile, runner.Request{Limits: limits})
	if err != nil || p.Reserve <= 0 || p.Reserve > capPico {
		return p, model.ErrInvalid
	}
	ro, err := sqlite.OpenContentReadOnly(ctx, data, nil)
	if err != nil {
		return p, err
	}
	defer ro.Close()
	st, err := ro.ContentStore(ctx)
	if err != nil {
		return p, err
	}
	configs := map[string]bool{}
	for _, id := range p.Parents.Jobs {
		j, e := st.LoadJob(ctx, auth, id)
		if e != nil {
			return p, e
		}
		if j.Principal != auth.Principal || j.SpaceID != "owner" || j.ConfigID != j.Config.ID() {
			return p, model.ErrDenied
		}
		configs[j.ConfigID] = true
	}
	for id := range configs {
		p.Configs = append(p.Configs, id)
	}
	sort.Strings(p.Configs)
	meta, err := sql.Open("sqlite", "file:"+filepath.Join(data, "minerva.db")+"?mode=ro&immutable=1")
	if err != nil {
		return p, err
	}
	defer meta.Close() // stays under OpenContentReadOnly's shared writer lock
	works, beliefs, err := installedWorks(ctx, meta, p.Configs)
	if err != nil {
		return p, err
	}
	p.Beliefs = beliefs
	convs := map[string]bool{}
	for _, w := range works {
		convs[w.ConversationID] = true
	}
	if len(works) != p.Parents.Windows || len(convs) != p.Parents.Conversations || (p.Parents.Beliefs > 0 && beliefs != p.Parents.Beliefs) {
		return p, model.ErrConflict
	}
	p.Conversations = len(convs)
	if err = os.Mkdir(dir, 0700); err != nil {
		return p, err
	}
	// A transient spool avoids a circular dependency between the final plan hash
	// and run creation. It is never resumed or authoritative; only run.db is used
	// after PLAN.json is published. No reservation or provider call happens here.
	spool, err := os.CreateTemp(dir, ".groups-*")
	if err != nil {
		return p, err
	}
	defer os.Remove(spool.Name())
	defer spool.Close()
	h := sha256.New()
	enc := json.NewEncoder(io.MultiWriter(spool, h))
	ctx = storage.WithSourceReuse(ctx)
	for at := 0; at < len(works); {
		if err = ctx.Err(); err != nil {
			return p, err
		}
		end := at + 1
		for end < len(works) && works[end].ConversationID == works[at].ConversationID && works[end].ConfigID == works[at].ConfigID && works[end].Ordinal == works[end-1].Ordinal+1 {
			end++
		}
		for at < end {
			n := min(3, end-at)
			if end-at == 4 {
				n = 2
			}
			var g group
			for {
				g, err = makeGroup(ctx, st, meta, works[at:at+n])
				if !errors.Is(err, errGroupSize) || n == 1 {
					break
				}
				n--
			}
			if err != nil {
				return p, err
			}
			g.ConfigID = works[at].ConfigID
			p.Groups++
			g.Order = p.Groups
			g.ID = batchGroupID(g)
			g.Fingerprint, err = runner.Fingerprint(g.request(), p.Profile)
			if err != nil {
				return p, err
			}
			req := g.request()
			req.AttemptID = strings.Repeat("0", 64)
			line, fp, e := client.Encode(req)
			if e != nil || fp != g.Fingerprint || len(line) > shardByteLimit {
				return p, model.ErrInvalid
			}
			in, out, zero := int64((len(g.Input)+len(instructions)+len(schema)+4099)/4), int64(2000), int64(0)
			cost, ok := prices.Cost(p.Profile, runner.Usage{InputTokens: &in, OutputTokens: &out, CacheReadTokens: &zero, CacheWriteTokens: &zero, CacheWrite1hTokens: &zero})
			if !ok || cost < 0 || cost > math.MaxInt64-p.EstimatedPico {
				return p, model.ErrInvalid
			}
			p.EstimatedPico += cost
			p.Windows += n
			p.FactsOmitted += g.FactsOmitted
			p.InputBytes += int64(len(g.Input))
			p.JSONLBytes += int64(len(line))
			if n == 1 {
				p.Singletons++
			}
			if err = enc.Encode(g); err != nil {
				return p, err
			}
			at += n
		}
	}
	if p.Groups < 1 || int64(p.Groups) > math.MaxInt64/p.Reserve {
		return p, model.ErrInvalid
	}
	p.GroupsSHA = ident.SHA256(hex.EncodeToString(h.Sum(nil)))
	b, err := json.Marshal(p)
	if err != nil {
		return p, err
	}
	p.ID = ident.HashBytes(b)
	db, err := rundb.Open(dir)
	if err != nil {
		return p, err
	}
	defer db.Close()
	if err = p.ensure(db); err != nil {
		return p, err
	}
	if err = db.Lease(p.scope(), "owner-gists-batch", time.Hour, time.Now()); err != nil {
		return p, err
	}
	if err = db.WithTx(func(tx *sql.Tx) error { _, e := tx.Exec(gistTables); return e }); err != nil {
		return p, err
	}
	if _, err = spool.Seek(0, io.SeekStart); err != nil {
		return p, err
	}
	scan := bufio.NewScanner(spool)
	scan.Buffer(make([]byte, 64<<10), 4<<20)
	for scan.Scan() {
		var g group
		if json.Unmarshal(scan.Bytes(), &g) != nil {
			return p, model.ErrInvalid
		}
		body := string(scan.Bytes())
		if err = db.WithTx(func(tx *sql.Tx) error {
			_, e := tx.Exec(`INSERT INTO gist_group(ord,id,body) VALUES(?,?,?)`, g.Order, g.ID, body)
			return e
		}); err != nil {
			return p, err
		}
		if err = db.AddTasks([]rundb.TaskSpec{{TaskID: g.ID, Kind: "gist", Scope: p.scope(), QID: g.ID, RequestSHA: ident.SHA256(g.Fingerprint), State: rundb.StateUnrun}}); err != nil {
			return p, err
		}
	}
	if err = scan.Err(); err != nil {
		return p, err
	}
	if err = replaceJSON(filepath.Join(dir, "PLAN.json"), p); err != nil {
		return p, err
	}
	return p, nil
}

func batchGroupID(g group) string {
	b, _ := json.Marshal(struct {
		Conversation, Config string
		Works                []model.WorkEpoch
		Input                string
	}{g.Conversation, g.ConfigID, g.Works, g.Input})
	return string(ident.HashBytes(append([]byte("owner-gists-batch-group/1\n"), b...)))
}

func loadGroup(db *rundb.DB, ord int) (group, []byte, error) {
	var g group
	var body string
	err := db.WithTx(func(tx *sql.Tx) error { return tx.QueryRow(`SELECT body FROM gist_group WHERE ord=?`, ord).Scan(&body) })
	if err != nil {
		return g, nil, err
	}
	if json.Unmarshal([]byte(body), &g) != nil || g.Order != ord || batchGroupID(g) != g.ID {
		return g, nil, model.ErrConflict
	}
	return g, []byte(body), nil
}

func loadBatchPlan(dir string) (batchPlan, error) {
	var p batchPlan
	b, err := os.ReadFile(filepath.Join(dir, "PLAN.json"))
	if err != nil {
		return p, err
	}
	if json.Unmarshal(b, &p) != nil || p.Version != batchPlanVersion || p.Groups < 1 || p.Reserve <= 0 || p.CapPico < p.Reserve {
		return p, model.ErrInvalid
	}
	id := p.ID
	p.ID = ""
	raw, _ := json.Marshal(p)
	p.ID = id
	if ident.HashBytes(raw) != id {
		return p, model.ErrConflict
	}
	client, err := batchClient(p.RunnerFile, false)
	if err != nil || model.RunnerProfileDigest(client.Profile()) != model.RunnerProfileDigest(p.Profile) {
		return p, model.ErrConflict
	}
	prices, err := readPrices(p.PriceFile)
	if err != nil || prices.PriceTableID() != p.PriceID {
		return p, model.ErrConflict
	}
	db, err := rundb.OpenReadOnly(dir)
	if err != nil {
		return p, err
	}
	defer db.Close()
	run, err := db.Run(p.scope())
	if err != nil || run.PlanSHA != p.ID || run.StageCapPico != p.CapPico || run.CallsCap != p.Groups || run.Billing != rundb.BillingMetered || run.MaxAttempts != 1 || len(run.Retry) != 0 || run.Extra != string(p.GroupsSHA) {
		return p, model.ErrConflict
	}
	h := sha256.New()
	windows := 0
	for i := 1; i <= p.Groups; i++ {
		g, raw, e := loadGroup(db, i)
		if e != nil {
			return p, e
		}
		fp, e := runner.Fingerprint(g.request(), p.Profile)
		if e != nil || fp != g.Fingerprint {
			return p, model.ErrConflict
		}
		h.Write(raw)
		h.Write([]byte{'\n'})
		windows += len(g.Works)
	}
	if windows != p.Windows || ident.SHA256(hex.EncodeToString(h.Sum(nil))) != p.GroupsSHA {
		return p, model.ErrConflict
	}
	return p, nil
}

func (p batchPlan) estimate() any {
	maxQueued := min(int64(p.Groups), p.CapPico/p.Reserve)
	return map[string]any{"plan_id": p.ID, "groups": p.Groups, "source_windows": p.Windows, "conversations": p.Conversations, "owned_beliefs_considered": p.Beliefs, "facts_omitted_from_input": p.FactsOmitted, "singleton_groups": p.Singletons, "input_bytes": p.InputBytes, "jsonl_bytes": p.JSONLBytes, "heuristic_usd": rundb.USD(p.EstimatedPico), "cap_usd": rundb.USD(p.CapPico), "reserve_per_call_usd": rundb.USD(p.Reserve), "total_worst_reserves_usd": rundb.USD(int64(p.Groups) * p.Reserve), "max_queued_by_initial_budget": maxQueued, "initial_reserve_waves": (int64(p.Groups) + maxQueued - 1) / maxQueued, "minimum_byte_shards": (p.JSONLBytes + shardByteLimit - 1) / shardByteLimit, "shard_byte_limit": shardByteLimit, "completion_window": "24h per batch; waves depend on actual settlement/unknown holds", "assumptions": "explicit Batch profile/price; uncached bytes/4 plus prompt/schema/framing4096; output2000 including reasoning; estimate is not a cap or completion guarantee"}
}
