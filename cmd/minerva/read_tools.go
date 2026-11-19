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
	var status model.MemoryStatusRequest
	var recall model.RecallRequest
	var evidence model.EvidenceRequest
	var span model.SpanRef
	var search model.SearchQuery
	var around model.SourceAroundRequest
	var timeline model.SourceTimelineRequest
	var nodes model.NodeListRequest
	var browse model.HeapBrowseRequest
	var heapPath model.HeapPathRequest
	var node model.NodeOpenRequest
	var req any
	switch name {
	case "memory status":
		req = &status
	case "heap node list", "heap node open":
		req = &browse
	case "heap path":
		req = &heapPath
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
	case "node list":
		req = &nodes
	case "node open":
		req = &node
	}
	if err = readToolRequest(o.requestPath, req); err != nil {
		return err
	}
	switch name {
	case "memory status":
		err = status.Validate()
	case "heap node list", "heap node open":
		err = browse.Validate(name == "heap node open")
	case "heap path":
		err = heapPath.Validate()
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
	case "node list":
		err = nodes.Validate()
	case "node open":
		err = node.Validate()
	}
	if err != nil {
		return err
	}
	started := time.Now()
	opts, err := projectMapOptions(o.projectMapPath)
	if err != nil {
		return err
	}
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
	case "memory status":
		result, err = svc.MemoryStatus(ctx, auth, status)
	case "heap node list":
		result, err = svc.ListHeapNodes(ctx, auth, browse)
	case "heap node open":
		result, err = svc.OpenHeapNode(ctx, auth, browse)
	case "heap path":
		result, err = svc.HeapPath(ctx, auth, heapPath)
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
	case "node list":
		result, err = svc.ListNodes(ctx, auth, nodes)
	case "node open":
		result, err = svc.OpenNode(ctx, auth, node)
	}
	if err != nil {
		return err
	}
	return encode(out, struct {
		Result    any   `json:"result"`
		ElapsedMS int64 `json:"elapsed_ms"`
	}{result, time.Since(started).Milliseconds()})
}

func projectMapOptions(path string) ([]minerva.Option, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, model.ErrInvalid
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxMemoryFile {
		return nil, model.ErrInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxMemoryFile+1))
	if err != nil {
		return nil, model.ErrInvalid
	}
	m, err := model.ParseProjectMap(raw)
	if err != nil {
		return nil, err
	}
	return []minerva.Option{minerva.WithProjectMap(m)}, nil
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
