package morpheus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

func homeOf(input []byte) string {
	var w model.WireConversation
	if json.Unmarshal(input, &w) != nil {
		return ""
	}
	return w.ContextID
}

func holeResult(err error) (RunResult, error) {
	return refusedBy(err, model.ReasonRawUnavailable)
}

// checkSemantic refuses a pinned config whose semantic versions this code does not implement:
// the mapping would otherwise be recorded under a MapperID/ConfigID it was not produced by.
// It reads only the stored config: no live dependency is needed.
func checkSemantic(cfg model.ExtractionConfig) error {
	if cfg.MappingVersion != model.MappingVersion || (cfg.ResolverVersion != model.ResolverVersion && cfg.ResolverVersion != model.ResolverExactVersion) || cfg.TimePolicy != model.TimePolicyVersion ||
		cfg.OutputSchemaVer != extraction.OutputSchemaVersion || cfg.VisibleParts != model.VisiblePartsVersion {
		return model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	return nil
}

func (e *Executor) postAccepted(ctx context.Context, s *session, jw jobWork, we model.WorkEpoch, att model.AttemptRecord) (RunResult, error) {
	if err := checkSemantic(jw.job.Config); err != nil {
		return refusedBy(err, "")
	}
	if err := s.check(ctx); err != nil {
		return refusedBy(err, model.ReasonLeaseLost)
	}
	token, err := e.st.ReclaimAcceptedFenced(ctx, e.auth, s.fence, we)
	if err != nil {
		if isBusy(err) {
			return RunResult{Disposition: DispBusy}, nil
		}
		if isFenceLoss(err) {
			return refusedBy(err, model.ReasonLeaseLost)
		}
		return holeResult(err)
	}
	payload, err := e.st.ReadArtifact(ctx, e.auth, att.OutputSHA, model.EpochRoot(we))
	if err != nil {
		return holeResult(err)
	}
	if sha(payload) != att.OutputSHA {
		return holeResult(fmt.Errorf("morpheus: stored output does not match its digest: %w", model.ErrConflict))
	}
	cp, err := e.st.LoadCapture(ctx, e.auth, we)
	if err != nil {
		return holeResult(err)
	}
	return e.publish(ctx, s, jw.job, we, att.ID, att.OutputSHA, payload, token, cp.Window, homeOf(cp.Input))
}

func (e *Executor) postSelected(ctx context.Context, s *session, jw jobWork, we model.WorkEpoch) (RunResult, error) {
	if err := checkSemantic(jw.job.Config); err != nil {
		return refusedBy(err, "")
	}
	so, err := e.st.LoadSelectedOutput(ctx, e.auth, we)
	if err != nil {
		return holeResult(err)
	}
	cp, err := e.st.LoadCapture(ctx, e.auth, we)
	if err != nil {
		return holeResult(err)
	}
	return e.mapAndRecord(ctx, s, jw.job, we, so.OutputSHA256, so.Bytes, cp.Window, homeOf(cp.Input))
}

// publish validates an accepted output and either rejects it atomically (schema_invalid, the
// spend stays) or selects and maps it. Every publication step is preceded by a lease check.
func (e *Executor) publish(ctx context.Context, s *session, job model.JobRecord, we model.WorkEpoch, attemptID, outSHA string, payload []byte, token model.ClaimToken, w model.WindowRef, home string) (RunResult, error) {
	out, derr := extraction.DecodeOutput(payload)
	if derr == nil {
		_, derr = out.Validate(w)
	}
	if derr != nil {
		var oe *extraction.OutputError
		if !errors.As(derr, &oe) {
			return refusedBy(derr, "")
		}
		if err := s.check(ctx); err != nil {
			return refusedBy(err, model.ReasonLeaseLost)
		}
		rec := model.SchemaInvalid{WorkEpoch: we, AttemptID: attemptID, OutputSHA256: outSHA, Reason: oe.Reason, Cause: oe.Cause}
		if err := e.st.RejectAccepted(ctx, e.auth, rec, s.fence); err != nil {
			return refusedBy(err, "")
		}
		return e.outcomeResult(ctx, we)
	}
	if err := s.check(ctx); err != nil {
		return refusedBy(err, model.ReasonLeaseLost)
	}
	ok, err := e.st.SelectOutput(ctx, e.auth, we, attemptID, outSHA, token)
	if err != nil {
		return refusedBy(err, "")
	}
	if !ok {
		return refusal(model.ErrConflict, model.ReasonDiscardedDup)
	}
	return e.mapAndRecord(ctx, s, job, we, outSHA, payload, w, home)
}

func (e *Executor) mapAndRecord(ctx context.Context, s *session, job model.JobRecord, we model.WorkEpoch, outSHA string, payload []byte, w model.WindowRef, home string) (RunResult, error) {
	out, err := extraction.DecodeOutput(payload)
	if err != nil {
		return refusedBy(err, "")
	}
	var mo extraction.MappedOutput
	err = storage.WithSliceReader(ctx, e.st, e.auth, func(read storage.SliceReader) error {
		var mapErr error
		mo, mapErr = extraction.MapOutput(out, extraction.MapParams{SpaceID: job.SpaceID, HomeContext: home, WorkKey: we.WorkKey, Epoch: we.Epoch, Window: w, Resolver: job.Config.ResolverVersion, Read: extraction.SliceReader(read)})
		return mapErr
	})
	if err != nil {
		var se *model.StaleError
		if errors.As(err, &se) {
			return refusedBy(err, se.Reason)
		}
		return holeResult(err)
	}
	body := model.MappingBody{Version: model.MappingBodyVersion, Outcome: mo.State}
	for _, it := range mo.Items {
		v := it.Verdict
		d := model.MappingDisposition{LocalID: v.LocalID, Rejected: v.Rejected}
		if v.Rejected {
			d.Reason, d.Cause = v.Reason, v.Cause
		} else {
			d.Notes = v.Notes
			body.Members = append(body.Members, model.MappingMember{Member: *it.Member, Spans: it.Spans})
		}
		body.Dispositions = append(body.Dispositions, d)
	}
	meta, err := body.Meta()
	if err != nil {
		return refusedBy(fmt.Errorf("morpheus: mapping is inconsistent: %w", model.ErrInvalid), "")
	}
	raw, err := model.EncodeMappingBody(body)
	if err != nil {
		return refusedBy(err, "")
	}
	rec := model.MappingRecord{WorkEpoch: we, OutputSHA256: outSHA, MapperID: job.Config.MapperID(), ConfigID: job.ConfigID, BodySHA256: sha(raw), Outcome: meta.Outcome,
		ItemsTotal: meta.ItemsTotal, ItemsAccepted: meta.ItemsAccepted, ItemsRejected: meta.ItemsRejected, Counts: meta.Counts, EvidenceCauses: meta.EvidenceCauses}
	if err := s.check(ctx); err != nil {
		return refusedBy(err, model.ReasonLeaseLost)
	}
	if err := e.st.RecordMapping(ctx, e.auth, rec, raw, s.fence); err != nil {
		return refusedBy(err, "")
	}
	return e.outcomeResult(ctx, we)
}
