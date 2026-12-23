package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/model"
)

type evidenceSearchParams struct {
	model.SearchEvidenceRequest
	Quotes bool `json:"quotes"`
}

// Keep explicit diagnostic strategies available; product defaults use both indexes and oMLX.
func semanticStrategy(s model.SearchStrategy) model.SearchStrategy {
	if s == "" || s == model.StrategyAutoV1 {
		return model.StrategyRerankV1
	}
	return s
}

func runSemanticCLI(ctx context.Context, out io.Writer, data, name string, o commandOptions, emb embed.Embedder) error {
	req := readRequest{ID: 1}
	var params any
	switch name {
	case "memory recall":
		var p model.RecallRequest
		if err := readToolRequest(o.requestPath, &p); err != nil {
			return model.ErrInvalid
		}
		if err := p.Validate(); err != nil {
			return model.ErrInvalid
		}
		req.Method, params = "memory.recall", p
	case "evidence search":
		req.Method, params = "evidence.search", evidenceSearchParams{
			SearchEvidenceRequest: model.SearchEvidenceRequest{SpaceID: o.space, Query: o.query, MaxItems: o.maxItems, Strategy: model.SearchStrategy(o.strategy)}, Quotes: o.quotes,
		}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	req.Params = raw
	start := time.Now()
	o.timeout = 5 * time.Minute
	client, err := connectOwner(ctx, data, o)
	if err != nil {
		return err
	}
	var result any
	if client != nil {
		defer client.Close()
		res := client.read(ctx, req)
		if res.Error != "" {
			return errors.New("read tool: " + res.Error)
		}
		result = res.Result
	} else {
		opts, err := serveOptions(o, emb)
		if err != nil {
			return err
		}
		svc, err := minerva.OpenReadOnly(ctx, data, opts...)
		if err != nil {
			return err
		}
		defer svc.Close()
		result, err = callReadMethod(ctx, svc, req, o.timeZone)
		if err != nil {
			return errors.New("read tool: " + readErrorCode(err))
		}
	}
	if name == "evidence search" {
		return encode(out, result)
	}
	return encode(out, struct {
		Result    any   `json:"result"`
		ElapsedMS int64 `json:"elapsed_ms"`
	}{result, time.Since(start).Milliseconds()})
}
