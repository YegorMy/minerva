package ownergists

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"aluna/minerva"
	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/model"
	"aluna/minerva/pricetable"
	"aluna/minerva/runner"
	"aluna/minerva/runner/openaicompat"
)

var shardName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type gistShard struct {
	ID, Binding, InputSHA, FileID, RemoteID string
	CreateIntent, Collected                 bool
	Remote                                  openaicompat.Batch
}

func openBatchDB(p batchPlan, dir string) (*rundb.DB, error) {
	db, err := rundb.Open(dir)
	if err != nil {
		return nil, err
	}
	if err = p.ensure(db); err == nil {
		err = db.Lease(p.scope(), "owner-gists-batch", 24*time.Hour, time.Now())
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func readShard(db *rundb.DB, id string) (gistShard, error) {
	s := gistShard{ID: id}
	if !shardName.MatchString(id) {
		return s, model.ErrInvalid
	}
	var raw string
	err := db.WithTx(func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT binding,input_sha,file_id,create_intent,remote_id,remote_json,collected FROM gist_shard WHERE id=?`, id).Scan(&s.Binding, &s.InputSHA, &s.FileID, &s.CreateIntent, &s.RemoteID, &raw, &s.Collected)
	})
	if err == nil && raw != "" {
		err = json.Unmarshal([]byte(raw), &s.Remote)
	}
	return s, err
}

func shardGroups(db *rundb.DB, id string) ([]int, error) {
	var ords []int
	err := db.WithTx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT group_ord FROM gist_shard_group WHERE shard_id=? ORDER BY ord`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ord int
			if err = rows.Scan(&ord); err != nil {
				return err
			}
			ords = append(ords, ord)
		}
		return rows.Err()
	})
	return ords, err
}

// prepareShard freezes explicit membership. Repeating the same name never picks
// more work, even after settlement. Admission and HTTP remain separate phases.
func (p batchPlan) prepareShard(ctx context.Context, dir, id string) (gistShard, error) {
	if !shardName.MatchString(id) {
		return gistShard{}, model.ErrInvalid
	}
	db, err := openBatchDB(p, dir)
	if err != nil {
		return gistShard{}, err
	}
	defer db.Close()
	if have, e := readShard(db, id); e == nil {
		return have, nil
	} else if !errors.Is(e, sql.ErrNoRows) {
		return have, e
	}
	ex, err := db.Exposure(p.scope())
	if err != nil {
		return gistShard{}, err
	}
	if ex.Total() < 0 || ex.Total() > p.CapPico {
		return gistShard{}, model.ErrConflict
	}
	maxCalls := min(int64(openaicompat.MaxBatchRequests), (p.CapPico-ex.Total())/p.Reserve)
	if maxCalls < 1 {
		return gistShard{}, rundb.ErrNotDispatchable
	}
	var candidates []int
	err = db.WithTx(func(tx *sql.Tx) error {
		rows, e := tx.Query(`SELECT g.ord FROM gist_group g JOIN task t ON t.task_id=g.id LEFT JOIN gist_shard_group m ON m.group_ord=g.ord WHERE m.group_ord IS NULL AND t.state='unrun' ORDER BY g.ord LIMIT ?`, maxCalls)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var ord int
			if e = rows.Scan(&ord); e != nil {
				return e
			}
			candidates = append(candidates, ord)
		}
		return rows.Err()
	})
	if err != nil {
		return gistShard{}, err
	}
	client, err := batchClient(p.RunnerFile, false)
	if err != nil {
		return gistShard{}, err
	}
	var ords []int
	var ids []string
	bytes := 0
	for _, ord := range candidates {
		if err = ctx.Err(); err != nil {
			return gistShard{}, err
		}
		g, _, e := loadGroup(db, ord)
		if e != nil {
			return gistShard{}, e
		}
		req := g.request()
		req.AttemptID = strings.Repeat("0", 64)
		line, fp, e := client.Encode(req)
		if e != nil || fp != g.Fingerprint {
			return gistShard{}, model.ErrConflict
		}
		if bytes+len(line) > shardByteLimit {
			break
		}
		bytes += len(line)
		ords = append(ords, ord)
		ids = append(ids, g.ID)
	}
	if len(ords) == 0 {
		return gistShard{}, rundb.ErrNotDispatchable
	}
	raw, _ := json.Marshal(struct {
		Plan   ident.SHA256
		Shard  string
		Groups []string
	}{p.ID, id, ids})
	s := gistShard{ID: id, Binding: string(ident.HashBytes(raw))}
	err = db.WithTx(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO gist_shard(id,binding,input_sha) VALUES(?,?,'')`, id, s.Binding); e != nil {
			return e
		}
		for i, ord := range ords {
			if _, e := tx.Exec(`INSERT INTO gist_shard_group(shard_id,ord,group_ord) VALUES(?,?,?)`, id, i, ord); e != nil {
				return e
			}
		}
		return nil
	})
	return s, err
}

func (p batchPlan) submit(ctx context.Context, dir, id string, client *openaicompat.BatchClient) (gistShard, error) {
	db, err := openBatchDB(p, dir)
	if err != nil {
		return gistShard{}, err
	}
	defer db.Close()
	s, err := readShard(db, id)
	if err != nil {
		return s, err
	}
	if model.RunnerProfileDigest(client.Profile()) != model.RunnerProfileDigest(p.Profile) {
		return s, model.ErrConflict
	}
	ords, err := shardGroups(db, id)
	if err != nil {
		return s, err
	}
	// Recheck source/facts under the canonical lock, then release it before HTTP.
	// Pending batches never hold a canonical writer across their 24h window.
	if s.RemoteID == "" && !s.CreateIntent {
		svc, e := minerva.Open(ctx, p.Data)
		if e != nil {
			return s, e
		}
		for _, ord := range ords {
			g, _, e := loadGroup(db, ord)
			if e == nil {
				e = (plan{Groups: []group{g}}).verify(ctx, svc)
			}
			if e != nil {
				svc.Close()
				return s, e
			}
		}
		if e = svc.Close(); e != nil {
			return s, e
		}
	}
	requests := make([]rundb.AdmitIn, 0, len(ords))
	for _, ord := range ords {
		g, _, e := loadGroup(db, ord)
		if e != nil {
			return s, e
		}
		requests = append(requests, rundb.AdmitIn{TaskID: g.ID, RunnerFP: g.Fingerprint, ReservePico: p.Reserve, Now: time.Now()})
	}
	queued, err := db.QueueBatch("gist:"+id, s.Binding, requests)
	if err != nil {
		return s, err
	}
	var input bytes.Buffer
	for i, ord := range ords {
		g, _, e := loadGroup(db, ord)
		if e != nil {
			return s, e
		}
		req := g.request()
		req.AttemptID = queued[i].CustomID
		line, fp, e := client.Encode(req)
		if e != nil || fp != queued[i].RunnerFP || input.Len()+len(line) > shardByteLimit {
			return s, model.ErrConflict
		}
		input.Write(line)
	}
	sha := string(ident.HashBytes(input.Bytes()))
	if s.InputSHA != "" && s.InputSHA != sha {
		return s, model.ErrConflict
	}
	if err = db.WithTx(func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE gist_shard SET input_sha=? WHERE id=?`, sha, id)
		return e
	}); err != nil {
		return s, err
	}
	s.InputSHA = sha
	if s.RemoteID != "" {
		return s, nil
	}
	if s.FileID == "" {
		if err = artifact.WriteFileSync(filepath.Join(dir, id+".input.jsonl"), input.Bytes()); err != nil {
			return s, err
		}
		s.FileID, err = client.Upload(ctx, id+".jsonl", input.Bytes())
		if err != nil {
			return s, err
		}
		if err = db.WithTx(func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE gist_shard SET file_id=? WHERE id=?`, s.FileID, id)
			return e
		}); err != nil {
			return s, err
		}
	}
	var remote openaicompat.Batch
	if s.CreateIntent {
		matches, e := client.Find(ctx, s.FileID, p.remoteBinding(s))
		if e != nil {
			return s, e
		}
		if len(matches) != 1 {
			return s, model.ErrConflict
		} // zero/multiple never permit Create
		remote = matches[0]
	} else {
		if err = db.WithTx(func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE gist_shard SET create_intent=1 WHERE id=?`, id)
			return e
		}); err != nil {
			return s, err
		}
		s.CreateIntent = true
		remote, err = client.Create(ctx, s.FileID, p.remoteBinding(s))
		if err != nil {
			return s, err
		}
	}
	if err = p.saveRemote(db, &s, remote); err != nil {
		return s, err
	}
	return s, nil
}

func (p batchPlan) remoteBinding(s gistShard) string { return string(p.ID) + ":" + s.ID }
func (p batchPlan) saveRemote(db *rundb.DB, s *gistShard, remote openaicompat.Batch) error {
	if remote.ID == "" || remote.InputFileID != s.FileID || remote.Endpoint != openaicompat.BatchEndpoint || remote.Metadata["minerva_plan"] != p.remoteBinding(*s) || (s.RemoteID != "" && s.RemoteID != remote.ID) {
		return model.ErrConflict
	}
	raw, err := json.Marshal(remote)
	if err != nil {
		return err
	}
	if err = db.WithTx(func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE gist_shard SET remote_id=?,remote_json=? WHERE id=?`, remote.ID, string(raw), s.ID)
		return e
	}); err != nil {
		return err
	}
	s.RemoteID = remote.ID
	s.Remote = remote
	return nil
}

// collect is repeatable. A failed GET only leaves a private .part; no result is
// parsed until its complete file is fsynced and renamed. It never calls Create.
func (p batchPlan) collect(ctx context.Context, dir, id string, client *openaicompat.BatchClient) (gistShard, error) {
	db, err := openBatchDB(p, dir)
	if err != nil {
		return gistShard{}, err
	}
	defer db.Close()
	s, err := readShard(db, id)
	if err != nil {
		return s, err
	}
	if s.RemoteID == "" || model.RunnerProfileDigest(client.Profile()) != model.RunnerProfileDigest(p.Profile) {
		return s, model.ErrConflict
	}
	remote, err := client.Poll(ctx, s.RemoteID)
	if err != nil {
		return s, err
	}
	if err = p.saveRemote(db, &s, remote); err != nil {
		return s, err
	}
	if !remote.Terminal() || s.Collected {
		return s, nil
	}
	prices, err := readPrices(p.PriceFile)
	if err != nil || prices.PriceTableID() != p.PriceID {
		return s, model.ErrConflict
	}
	for _, fileID := range []string{remote.OutputFileID, remote.ErrorFileID} {
		if fileID == "" {
			continue
		}
		// The provider's resource IDs were checked by its transport. Use a local
		// digest for filenames so even metadata never supplies a path component.
		path := filepath.Join(dir, id+"."+string(ident.HashBytes([]byte(fileID)))+".jsonl")
		if _, e := os.Stat(path); os.IsNotExist(e) {
			if err = downloadBatchFile(ctx, client, fileID, path); err != nil {
				return s, err
			}
		} else if e != nil {
			return s, e
		}
		if err = p.collectFile(ctx, db, s, client, prices, path); err != nil {
			return s, err
		}
	}
	var missing []rundb.FinishIn
	err = db.WithTx(func(tx *sql.Tx) error {
		rows, e := tx.Query(`SELECT a.id,a.claim_seq FROM queued_batch_member m JOIN attempt a ON a.id=m.attempt_id WHERE m.batch_id=? AND a.status='running' ORDER BY m.ordinal`, "gist:"+id)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var in rundb.FinishIn
			if e = rows.Scan(&in.AttemptID, &in.ClaimSeq); e != nil {
				return e
			}
			in.Status = string(rundb.StateUnknown)
			in.ErrorCode = "batch_result_missing"
			in.Now = time.Now()
			missing = append(missing, in)
		}
		return rows.Err()
	})
	if err != nil {
		return s, err
	}
	for _, in := range missing {
		if _, err = db.Finish(in); err != nil {
			return s, err
		}
	}
	err = db.WithTx(func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE gist_shard SET collected=1 WHERE id=?`, id); return e })
	s.Collected = err == nil
	return s, err
}

func downloadBatchFile(ctx context.Context, client *openaicompat.BatchClient, id, path string) error {
	f, err := os.OpenFile(path+".part", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = client.Download(ctx, id, f); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(path+".part", path); err != nil {
		return err
	}
	return artifact.SyncDir(filepath.Dir(path))
}

func (p batchPlan) collectFile(ctx context.Context, db *rundb.DB, s gistShard, client *openaicompat.BatchClient, prices *pricetable.Table, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 4<<20)
	for scan.Scan() {
		if err = ctx.Err(); err != nil {
			return err
		}
		item, e := openaicompat.ParseBatchItem(scan.Bytes())
		if e != nil {
			return e
		}
		var ord int
		var admission rundb.QueuedAdmission
		e = db.WithTx(func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT g.ord,m.task_id,m.attempt_id,a.claim_seq,m.runner_fp FROM queued_batch_member m JOIN attempt a ON a.id=m.attempt_id JOIN gist_group g ON g.id=m.task_id WHERE m.batch_id=? AND m.custom_id=?`, "gist:"+s.ID, item.ID).Scan(&ord, &admission.TaskID, &admission.AttemptID, &admission.ClaimSeq, &admission.RunnerFP)
		})
		if e != nil {
			return model.ErrConflict
		}
		g, _, e := loadGroup(db, ord)
		if e != nil {
			return e
		}
		if g.ID != admission.TaskID || g.Fingerprint != admission.RunnerFP {
			return model.ErrConflict
		}
		lineSHA := string(ident.HashBytes(scan.Bytes()))
		// Pin the line BEFORE Finish. A crash on either side replays the same
		// evidence; Finish itself atomically prevents duplicate money booking.
		e = db.WithTx(func(tx *sql.Tx) error {
			var have string
			e := tx.QueryRow(`SELECT line_sha FROM gist_result WHERE attempt_id=?`, admission.AttemptID).Scan(&have)
			if e == nil {
				if have != lineSHA {
					return model.ErrConflict
				}
				return nil
			}
			if e != sql.ErrNoRows {
				return e
			}
			_, e = tx.Exec(`INSERT INTO gist_result(attempt_id,line_sha) VALUES(?,?)`, admission.AttemptID, lineSHA)
			return e
		})
		if e != nil {
			return e
		}
		req := g.request()
		req.AttemptID = item.ID
		res, e := client.Decode(ctx, req, item)
		if e != nil {
			return e
		}
		in := classifyGist(g, p.Profile, prices, res)
		in.AttemptID = admission.AttemptID
		in.ClaimSeq = admission.ClaimSeq
		in.Now = time.Now()
		if _, e = db.Finish(in); e != nil {
			return e
		}
	}
	return scan.Err()
}

func classifyGist(g group, profile runner.Profile, prices *pricetable.Table, res runner.Result) rundb.FinishIn {
	in := rundb.FinishIn{Status: string(rundb.StateUnknown), ErrorCode: string(res.ErrorCode), Usage: res.Usage}
	basis := res.Usage.Billing
	if basis != nil && basis.Validate() == nil && basis.Certainty == runner.BillingFreeProven && basis.Evidence == runner.EvidenceNoRequest && res.Usage.ProviderRequests != nil && *res.Usage.ProviderRequests == 0 && (res.Status == runner.StatusCancelled || res.Status == runner.StatusFailed) {
		in.Status = rundb.StatusCancelled
		in.CostKnown = true
		return in
	}
	if res.Status == runner.StatusUnknown {
		return in
	}
	in.CostPico, in.CostKnown = prices.Cost(profile, res.Usage)
	in.Status = string(rundb.StateFailed)
	if res.Status == runner.StatusOK {
		in.OutputJSON = string(res.Payload)
		in.OutputSHA = ident.HashBytes(res.Payload)
		if _, err := g.write(res.Payload); err == nil {
			in.Status = string(rundb.StateAccepted)
			in.ErrorCode = ""
		} else {
			in.Status = string(rundb.StateProtocolError)
			in.ErrorCode = supportCode(err)
		}
	}
	return in
}
