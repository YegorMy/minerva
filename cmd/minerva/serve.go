package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"aluna/minerva"
	"aluna/minerva/embed"
	"aluna/minerva/model"
)

type readRequest struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type readResponse struct {
	ID        int64  `json:"id"`
	Result    any    `json:"result,omitempty"`
	Error     string `json:"error,omitempty"`
	ElapsedMS int64  `json:"elapsed_ms"`
}

// One read session holds the shared store lock until EOF or cancellation. It must
// be closed before any import, apply, index build or deletion can open a writer.
func runServe(ctx context.Context, in io.ReadCloser, out io.Writer, data string, o commandOptions, emb embed.Embedder) error {
	opts, err := projectMapOptions(o.projectMapPath)
	if err != nil {
		return errors.New("invalid project map")
	}
	if emb != nil {
		opts = append(opts, minerva.WithEmbedder(emb))
	}
	svc, err := minerva.OpenReadRuntime(ctx, data, opts...)
	if err != nil {
		return errors.New("cannot open read session")
	}
	defer svc.Close()
	// Closing stdin interrupts an idle scan on SIGTERM as well as an active call.
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
			in.Close()
		case <-done:
		}
	}()
	defer func() { close(done); <-stopped }()
	if err := encode(out, struct {
		Ready string `json:"ready"`
	}{"minerva-read/1"}); err != nil {
		return err
	}
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64<<10), maxMemoryFile+1)
	for scanner.Scan() {
		var req readRequest
		started := time.Now()
		res := readResponse{}
		if decodeReadRequest(bytes.NewReader(scanner.Bytes()), &req) != nil || req.ID <= 0 {
			res.Error = "invalid"
		} else {
			res.ID = req.ID
			callCtx, cancel := context.WithTimeout(ctx, o.timeout)
			result, err := callReadMethod(callCtx, svc, req)
			cancel()
			if err != nil {
				res.Error = readErrorCode(err)
			} else {
				res.Result = result
			}
		}
		res.ElapsedMS = time.Since(started).Milliseconds()
		if err := encode(out, res); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if scanner.Err() != nil {
		return errors.New("read session input failed")
	}
	return nil
}

func callReadMethod(ctx context.Context, svc *minerva.Service, req readRequest) (any, error) {
	auth := model.Auth{Principal: "local-owner", Owner: true}
	decode := func(dst any) error { return decodeReadRequest(bytes.NewReader(req.Params), dst) }
	switch req.Method {
	case "node.list":
		var p model.NodeListRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		return svc.ListNodes(ctx, auth, p)
	case "node.open":
		var p model.NodeOpenRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		return svc.OpenNode(ctx, auth, p)
	case "source.search":
		var p model.SearchQuery
		if err := decode(&p); err != nil {
			return nil, err
		}
		return svc.SearchSources(ctx, auth, p)
	case "source.around":
		var p model.SourceAroundRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		return svc.SourceAround(ctx, auth, p)
	case "source.timeline":
		var p model.SourceTimelineRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		return svc.SourceTimeline(ctx, auth, p)
	case "memory.status":
		var p model.MemoryStatusRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		return svc.MemoryStatus(ctx, auth, p)
	case "memory.recall":
		var p model.RecallRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		return svc.Recall(ctx, auth, p)
	case "memory.evidence":
		var p model.EvidenceRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		return svc.Evidence(ctx, auth, p)
	case "evidence.open":
		var p model.SpanRef
		if err := decode(&p); err != nil {
			return nil, err
		}
		return svc.OpenSpan(ctx, auth, p)
	case "evidence.search":
		var p struct {
			model.SearchEvidenceRequest
			Quotes bool `json:"quotes"`
		}
		if err := decode(&p); err != nil {
			return nil, err
		}
		return searchEvidence(ctx, svc, auth, p.SearchEvidenceRequest, p.Quotes)
	default:
		return nil, model.ErrInvalid
	}
}

func readErrorCode(err error) string {
	for _, kind := range []struct {
		err  error
		code string
	}{{model.ErrDenied, "denied"}, {model.ErrDeleted, "deleted"}, {model.ErrNotFound, "not_found"}, {model.ErrInvalid, "invalid"}, {model.ErrConflict, "conflict"}, {context.Canceled, "canceled"}, {context.DeadlineExceeded, "timeout"}} {
		if errors.Is(err, kind.err) {
			return kind.code
		}
	}
	return "failed"
}
