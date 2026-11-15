package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"aluna/minerva"
	"aluna/minerva/embed"
	"aluna/minerva/model"
)

// All failure messages are independent of provider, request and source contents.
func runReadTool(ctx context.Context, out io.Writer, data, name string, o commandOptions, emb embed.Embedder) (err error) {
	defer func() {
		if err != nil {
			for _, kind := range []error{model.ErrDenied, model.ErrDeleted, model.ErrNotFound, model.ErrInvalid, model.ErrConflict, context.Canceled, context.DeadlineExceeded} {
				if errors.Is(err, kind) {
					err = fmt.Errorf("read tool: %w", kind)
					return
				}
			}
			err = errors.New("read tool failed")
		}
	}()
	var recall model.RecallRequest
	var evidence model.EvidenceRequest
	var span model.SpanRef
	var search model.SearchQuery
	var around model.SourceAroundRequest
	var timeline model.SourceTimelineRequest
	var req any
	switch name {
	case "memory recall":
		req = &recall
	case "memory evidence":
		req = &evidence
	case "evidence open":
		req = &span
	case "source search":
		req = &search
	case "source around":
		req = &around
	case "source timeline":
		req = &timeline
	}
	if err = readToolRequest(o.requestPath, req); err != nil {
		return err
	}
	switch name {
	case "memory recall":
		err = recall.Validate()
	case "memory evidence":
		err = evidence.Validate()
	case "evidence open":
		err = span.ValidateShape()
	case "source search":
		err = search.Validate()
	case "source around":
		err = around.Validate()
	case "source timeline":
		err = timeline.Validate()
	}
	if err != nil {
		return err
	}
	started := time.Now()
	var opts []minerva.Option
	if emb != nil {
		opts = append(opts, minerva.WithEmbedder(emb))
	}
	svc, err := minerva.OpenReadOnly(ctx, data, opts...)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := svc.Close(); err == nil {
			err = closeErr
		}
	}()
	auth := model.Auth{Principal: "local-owner", Owner: true}
	var result any
	switch name {
	case "memory recall":
		result, err = svc.Recall(ctx, auth, recall)
	case "memory evidence":
		result, err = svc.Evidence(ctx, auth, evidence)
	case "evidence open":
		result, err = svc.OpenSpan(ctx, auth, span)
	case "source search":
		result, err = svc.SearchSources(ctx, auth, search)
	case "source around":
		result, err = svc.SourceAround(ctx, auth, around)
	case "source timeline":
		result, err = svc.SourceTimeline(ctx, auth, timeline)
	}
	if err != nil {
		return err
	}
	return encode(out, struct {
		Result    any   `json:"result"`
		ElapsedMS int64 `json:"elapsed_ms"`
	}{result, time.Since(started).Milliseconds()})
}

func readToolRequest(path string, req any) error {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxMemoryFile {
		return model.ErrInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return model.ErrInvalid
	}
	defer f.Close()
	return decodeReadRequest(f, req)
}

func decodeReadRequest(r io.Reader, req any) error {
	d := json.NewDecoder(io.LimitReader(r, maxMemoryFile+1))
	d.DisallowUnknownFields()
	if d.Decode(req) != nil || d.Decode(new(any)) != io.EOF || d.InputOffset() > maxMemoryFile {
		return model.ErrInvalid
	}
	return nil
}
