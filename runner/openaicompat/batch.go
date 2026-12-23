package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"path/filepath"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/YegorMy/minerva/runner"
)

const (
	BatchKind           = "openai-batch"
	BatchAdapterVersion = "openai-batch/1"
	BatchEndpoint       = "/v1/chat/completions"
	MaxBatchRequests    = 50_000
	MaxBatchFileBytes   = 200_000_000
)

// BatchClient uses the same native-JSON codec as the synchronous adapter. It
// never waits for generation in Generate: hosts use explicit upload/create/poll/
// download calls and persist submit intent before Create. No method retries.
type BatchClient struct{ codec *Backend }

func NewBatch(cfg Config) (*BatchClient, error) {
	if cfg.SchemaMode != runner.SchemaModeNative {
		return nil, invalid("batch requires native schema mode")
	}
	b, err := New(cfg)
	if err != nil {
		return nil, err
	}
	b.profile.Kind, b.profile.AdapterVersion = BatchKind, BatchAdapterVersion
	return &BatchClient{codec: b}, nil
}
func (b *BatchClient) Profile() runner.Profile { return b.codec.Profile() }

// Generate refuses synchronous execution without making a provider request.
func (b *BatchClient) Generate(context.Context, runner.Request) runner.Completion {
	return fail(runner.CodeUnsupported, "batch profiles require explicit submit/collect", runner.Usage{ProviderRequests: count(0), Billing: &runner.BillingBasis{Certainty: runner.BillingFreeProven, Evidence: runner.EvidenceNoRequest}})
}

// Encode prepares one JSONL line and its runner fingerprint, without network.
// The opaque custom_id is the attempt ID (at most 64 UTF-8 bytes).
func (b *BatchClient) Encode(req runner.Request) ([]byte, string, error) {
	prepared, _, err := runner.Prepare(req)
	if err != nil {
		return nil, "", err
	}
	if len(prepared.AttemptID) > 64 {
		return nil, "", invalid("batch attempt ID exceeds 64 bytes")
	}
	fp, err := runner.Fingerprint(prepared, b.Profile())
	if err != nil {
		return nil, "", err
	}
	body, err := b.codec.encodeRequest(prepared)
	if err != nil {
		return nil, "", err
	}
	line, err := json.Marshal(struct {
		ID     string          `json:"custom_id"`
		Method string          `json:"method"`
		URL    string          `json:"url"`
		Body   json.RawMessage `json:"body"`
	}{prepared.AttemptID, http.MethodPost, BatchEndpoint, body})
	return append(line, '\n'), fp, err
}

// Batch is provider metadata only. Source content appears only in result files.
type Batch struct {
	ID           string            `json:"id"`
	InputFileID  string            `json:"input_file_id"`
	Endpoint     string            `json:"endpoint"`
	Status       string            `json:"status"`
	OutputFileID string            `json:"output_file_id"`
	ErrorFileID  string            `json:"error_file_id"`
	Metadata     map[string]string `json:"metadata"`
	Counts       struct {
		Total     int `json:"total"`
		Completed int `json:"completed"`
		Failed    int `json:"failed"`
	} `json:"request_counts"`
}

func (b Batch) Terminal() bool {
	switch b.Status {
	case "completed", "failed", "expired", "cancelled":
		return true
	}
	return false
}

// BatchError reports transport/status metadata, never a body, URL or secret.
// A failed Create with Dispatched=true may have created the remote batch. The
// host must retain its submit intent and resolve it read-only instead of retrying.
type BatchError struct {
	HTTPStatus int
	Dispatched bool
	cause      error
}

func (e *BatchError) Error() string { return "runner/openaicompat: batch request failed" }
func (e *BatchError) Unwrap() error { return e.cause }

var batchResourceID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

func (b *BatchClient) Upload(ctx context.Context, name string, jsonl []byte) (string, error) {
	if len(jsonl) == 0 || len(jsonl) > MaxBatchFileBytes {
		return "", invalid("batch input file outside byte limit")
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	if err := w.WriteField("purpose", "batch"); err != nil {
		return "", err
	}
	f, err := w.CreateFormFile("file", filepath.Base(name))
	if err != nil {
		return "", invalid("invalid batch filename")
	}
	if _, err = f.Write(jsonl); err != nil {
		return "", err
	}
	if err = w.Close(); err != nil {
		return "", err
	}
	raw, err := b.request(ctx, http.MethodPost, "/files", w.FormDataContentType(), &body)
	if err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &out) != nil || !batchResourceID.MatchString(out.ID) {
		return "", invalid("malformed uploaded file metadata")
	}
	return out.ID, nil
}

func (b *BatchClient) Create(ctx context.Context, fileID, planID string) (Batch, error) {
	if !batchResourceID.MatchString(fileID) || planID == "" || len(planID) > 256 {
		return Batch{}, invalid("invalid batch binding")
	}
	body, _ := json.Marshal(struct {
		File     string            `json:"input_file_id"`
		Endpoint string            `json:"endpoint"`
		Window   string            `json:"completion_window"`
		Metadata map[string]string `json:"metadata"`
	}{fileID, BatchEndpoint, "24h", map[string]string{"minerva_plan": planID}})
	raw, err := b.request(ctx, http.MethodPost, "/batches", "application/json", bytes.NewReader(body))
	if err != nil {
		return Batch{}, err
	}
	return parseBatch(raw)
}
func (b *BatchClient) Poll(ctx context.Context, id string) (Batch, error) {
	if !batchResourceID.MatchString(id) {
		return Batch{}, invalid("invalid batch ID")
	}
	raw, err := b.request(ctx, http.MethodGet, "/batches/"+id, "", nil)
	if err != nil {
		return Batch{}, err
	}
	return parseBatch(raw)
}

// Find resolves an uncertain Create read-only by the saved input file and plan.
// Zero or multiple matches never authorize another Create.
func (b *BatchClient) Find(ctx context.Context, fileID, planID string) ([]Batch, error) {
	var out []Batch
	after := ""
	for {
		path := "/batches?limit=100"
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		raw, err := b.request(ctx, http.MethodGet, path, "", nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Data []Batch `json:"data"`
			More bool    `json:"has_more"`
			Last string  `json:"last_id"`
		}
		if json.Unmarshal(raw, &page) != nil {
			return nil, invalid("malformed batch list")
		}
		for _, v := range page.Data {
			if v.InputFileID == fileID && v.Metadata["minerva_plan"] == planID {
				out = append(out, v)
			}
		}
		if !page.More {
			return out, nil
		}
		if page.Last == "" || page.Last == after {
			return nil, invalid("malformed batch pagination")
		}
		after = page.Last
	}
}

// Download streams an output/error file to a host-owned private writer. It does
// not parse or log model content. Cancellation closes the HTTP response.
func (b *BatchClient) Download(ctx context.Context, id string, dst io.Writer) error {
	if !batchResourceID.MatchString(id) || dst == nil {
		return invalid("invalid batch result file")
	}
	ctx, cancel := batchDeadline(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.codec.profile.BaseURL+"/files/"+id+"/content", nil)
	if err != nil {
		return invalid("cannot build file request")
	}
	b.headers(req, "")
	resp, err := b.codec.client.Do(req)
	if err != nil {
		return &BatchError{cause: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &BatchError{HTTPStatus: resp.StatusCode, Dispatched: true}
	}
	if _, err = io.Copy(dst, resp.Body); err != nil {
		return &BatchError{HTTPStatus: resp.StatusCode, Dispatched: true, cause: err}
	}
	return nil
}

func parseBatch(raw []byte) (Batch, error) {
	var v Batch
	if json.Unmarshal(raw, &v) != nil || !batchResourceID.MatchString(v.ID) || !batchResourceID.MatchString(v.InputFileID) || v.Endpoint != BatchEndpoint || v.Counts.Total < 0 || v.Counts.Completed < 0 || v.Counts.Failed < 0 || v.Counts.Completed > v.Counts.Total || v.Counts.Failed > v.Counts.Total-v.Counts.Completed {
		return v, invalid("malformed batch metadata")
	}
	switch v.Status {
	case "validating", "failed", "in_progress", "finalizing", "completed", "expired", "cancelling", "cancelled":
		return v, nil
	}
	return v, invalid("unknown batch status")
}
func batchDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, 2*time.Minute)
}
func (b *BatchClient) headers(r *http.Request, contentType string) {
	r.Header.Set("Accept", "application/json")
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	if b.codec.apiKey != "" {
		r.Header.Set("Authorization", "Bearer "+b.codec.apiKey)
	}
}
func (b *BatchClient) request(ctx context.Context, method, path, contentType string, body io.Reader) ([]byte, error) {
	ctx, cancel := batchDeadline(ctx)
	defer cancel()
	var sent atomic.Bool
	trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { sent.Store(true) }}
	r, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), method, b.codec.profile.BaseURL+path, body)
	if err != nil {
		return nil, invalid("cannot build batch request")
	}
	b.headers(r, contentType)
	resp, err := b.codec.client.Do(r)
	if err != nil {
		return nil, &BatchError{Dispatched: sent.Load(), cause: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &BatchError{HTTPStatus: resp.StatusCode, Dispatched: sent.Load()}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(b.codec.maxResp)+1))
	if err != nil || len(raw) > b.codec.maxResp || runner.ValidateStrictJSON(raw, 32) != nil {
		return nil, &BatchError{HTTPStatus: resp.StatusCode, Dispatched: sent.Load(), cause: err}
	}
	return raw, nil
}

// BatchItem is one opaque custom_id and its completion or provider error.
type BatchItem struct {
	ID       string `json:"custom_id"`
	Response *struct {
		Status int             `json:"status_code"`
		Body   json.RawMessage `json:"body"`
	} `json:"response"`
	Error *struct {
		Code string `json:"code"`
	} `json:"error"`
}

func ParseBatchItem(raw []byte) (BatchItem, error) {
	var v BatchItem
	if len(raw) > defaultMaxResponseBytes || runner.ValidateStrictJSON(raw, 32) != nil || json.Unmarshal(raw, &v) != nil || v.ID == "" || (v.Response == nil) == (v.Error == nil) {
		return v, invalid("malformed batch output line")
	}
	return v, nil
}

type collectedBackend struct {
	p runner.Profile
	c runner.Completion
}

func (b collectedBackend) Profile() runner.Profile                                    { return b.p }
func (b collectedBackend) Generate(context.Context, runner.Request) runner.Completion { return b.c }

// Decode uses the same completion/schema validation as Run, without HTTP or a
// second provider attempt. The caller binds the item to its persisted request.
func (b *BatchClient) Decode(ctx context.Context, req runner.Request, item BatchItem) (runner.Result, error) {
	if item.ID != req.AttemptID {
		return runner.Result{}, invalid("batch custom_id mismatch")
	}
	c := runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome}
	switch {
	case item.Error != nil && item.Error.Code == "batch_expired":
		c = fail(runner.CodeInvalidRequest, "batch_expired", runner.Usage{ProviderRequests: count(0), Billing: &runner.BillingBasis{Certainty: runner.BillingFreeProven, Evidence: runner.EvidenceNoRequest}})
	case item.Response != nil && item.Response.Status >= 200 && item.Response.Status < 300:
		c = b.codec.decodeResponse(item.Response.Body)
		if c.Usage.InputTokens != nil && c.Usage.OutputTokens != nil {
			evidence := runner.EvidenceStopOther
			if c.Status == runner.StatusOK {
				evidence = runner.EvidenceStopOK
			}
			c.Usage.Billing = &runner.BillingBasis{Certainty: runner.BillingChargeable, Evidence: evidence}
		}
	}
	// Collection is decoding an already executed request. A cancelled collector
	// must never turn measured provider usage into a pre-dispatch zero-cost result.
	return runner.Run(context.WithoutCancel(ctx), collectedBackend{b.Profile(), c}, req)
}

var _ runner.Backend = (*BatchClient)(nil)
