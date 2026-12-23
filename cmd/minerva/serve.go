package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"syscall"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/internal/adapters/aluna"
	"github.com/YegorMy/minerva/internal/ownersocket"
	"github.com/YegorMy/minerva/model"
	rerankcfg "github.com/YegorMy/minerva/rerank/config"
)

type readRequest = ownersocket.Request
type readResponse = ownersocket.Response

// A JSONL client uses the active owner, or opens the legacy idle reader.
func runServe(ctx context.Context, in io.ReadCloser, out io.Writer, data string, o commandOptions, emb embed.Embedder) error {
	client, err := connectOwner(ctx, data, o)
	if err != nil {
		return err
	}
	if client != nil {
		defer client.Close()
		return serveLines(ctx, in, out, o, client.read)
	}
	opts, err := serveOptions(o, emb)
	if err != nil {
		return err
	}
	svc, err := minerva.OpenReadRuntime(ctx, data, opts...)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return errors.New("store owner or writer is active but the owner socket is unavailable")
		}
		return errors.New("cannot open read session")
	}
	defer svc.Close()
	return serveLines(ctx, in, out, o, func(ctx context.Context, req readRequest) readResponse {
		return dispatchRead(ctx, svc, req, o.timeZone)
	})
}

func serveOptions(o commandOptions, emb embed.Embedder) ([]minerva.Option, error) {
	opts, err := projectMapOptions(o.projectMapPath)
	if err != nil {
		return nil, errors.New("invalid project map")
	}
	if emb != nil {
		opts = append(opts, minerva.WithEmbedder(emb))
	}
	if o.rerankConfig != "" {
		settings, err := rerankcfg.Read(o.rerankConfig)
		if err != nil {
			return nil, err
		}
		r, err := rerankcfg.New(settings, rerankcfg.Options{})
		if errors.Is(err, rerankcfg.ErrHosted) {
			return nil, errors.New("rerank config requires a loopback endpoint")
		}
		if err != nil {
			return nil, err
		}
		if emb == nil {
			return nil, errors.New("--rerank-config requires --embedding-config for standalone search or owner")
		}
		opts = append(opts, minerva.WithReranker(r, settings.SearchProfile(emb.Profile(), r.Profile())))
	}
	return opts, nil
}

func dispatchRead(ctx context.Context, svc *minerva.Service, req readRequest, zone string) readResponse {
	result, err := callReadMethod(ctx, svc, req, zone)
	if err != nil {
		detail := model.TaskFieldRule(err)
		if errors.Is(err, model.ErrHeapUnpublished) {
			detail = "no heap generation has been published for this space"
		}
		return readResponse{ID: req.ID, Error: readErrorCode(err), Detail: detail}
	}
	return readResponse{ID: req.ID, Result: result}
}

func serveLines(ctx context.Context, in io.ReadCloser, out io.Writer, o commandOptions, call func(context.Context, readRequest) readResponse) error {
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
			callCtx, cancel := context.WithTimeout(ctx, o.timeout)
			res = call(callCtx, overviewDefault(req, o.timeZone))
			cancel()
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

// Apply the serving process's calendar only when the caller omitted its own.
func overviewDefault(req readRequest, zone string) readRequest {
	if req.Method != "context.overview" || zone == "" {
		return req
	}
	var p model.ContextOverviewRequest
	if decodeReadRequest(bytes.NewReader(req.Params), &p) == nil && p.TimeZone == "" {
		p.TimeZone = zone
		req.Params, _ = json.Marshal(p)
	}
	return req
}

// areaReadMethods are the only reads open to a reader limited to areas.
var areaReadMethods = []string{"context.find", "area.tree", "memo.read", "context.overview", "task.list", "project_note.read"}

func callReadMethod(ctx context.Context, svc *minerva.Service, req readRequest, zone string) (any, error) {
	if req.Areas != nil && !slices.Contains(areaReadMethods, req.Method) {
		return nil, model.ErrDenied
	}
	auth := model.Auth{Principal: "local-owner", Owner: true}
	decode := func(dst any) error { return decodeReadRequest(bytes.NewReader(req.Params), dst) }
	reader := func(space string) (model.Auth, error) {
		who := model.Auth{Principal: "local-reader", Spaces: []string{space}, Areas: req.Areas}
		if req.Agent != "" {
			if !model.ValidAgentName(req.Agent) {
				return model.Auth{}, model.ErrInvalid
			}
			who.Principal = "agent:" + req.Agent
		}
		return who, nil
	}
	switch req.Method {
	case "memo.read":
		var p model.MemoRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		return svc.ReadMemo(ctx, who, p)
	case ownersocket.CardSurfaceMethod:
		var p model.SurfaceCardsRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		return svc.SurfaceCards(ctx, who, p)
	case "aluna.event":
		var p model.JournalEventLookup
		if err := decode(&p); err != nil {
			return nil, err
		}
		if p.SessionID == "" {
			return nil, model.ErrInvalid
		}
		return svc.LookupCurrent(ctx, auth, model.LookupKey{Space: p.SpaceID, Provider: "aluna", Origin: p.Origin, ConversationExternalID: aluna.SessionKey(p.SessionID), EventExternalID: p.EventID})
	case "card.read":
		var p model.CardLookup
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		return svc.ReadCard(ctx, who, p)
	case "project_note.read":
		var p model.ProjectNoteLookup
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		return svc.ReadProjectNotes(ctx, who, p)
	case "task.list":
		var p model.TaskListRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		return svc.ListTasks(ctx, who, p)
	case "task.history":
		var p model.TaskHistoryRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		return svc.TaskHistory(ctx, who, p)
	case "task.conversation_history":
		var p model.ConversationTaskHistoryRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		return svc.ConversationTaskHistory(ctx, who, p)
	case "task_tag.list":
		var p model.TaskTagLookup
		if err := decode(&p); err != nil {
			return nil, err
		}
		return svc.ListTaskTags(ctx, auth, p)
	case "conversation_tag.list":
		var p model.TaggedConversationRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		return svc.ListTaggedConversations(ctx, who, p)
	case "context.marks":
		var p model.MarkLookup
		if err := decode(&p); err != nil {
			return nil, err
		}
		return svc.FindOwnerMarks(ctx, auth, p)
	case "context.overview":
		var p model.ContextOverviewRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		return svc.ContextOverview(ctx, who, p)
	case "tag.find":
		var p model.TagFind
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		return svc.FindTags(ctx, who, p)
	case "area.tree":
		var p model.AreaTreeRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		return svc.AreaTree(ctx, who, p)
	case "context.find":
		var p model.ContextLookup
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		return svc.FindOwnerContexts(ctx, who, p)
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
	case "heap.node.list", "heap.node.open":
		var p model.HeapBrowseRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		if req.Method == "heap.node.list" {
			return svc.ListHeapNodes(ctx, who, p)
		}
		return svc.OpenHeapNode(ctx, who, p)
	case "heap.path":
		var p model.HeapPathRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		who, err := reader(p.SpaceID)
		if err != nil {
			return nil, err
		}
		return svc.HeapPath(ctx, who, p)
	case "source.search":
		var p sourceSearchParams
		if err := decode(&p); err != nil {
			return nil, err
		}
		q, err := p.query(zone)
		if err != nil {
			return nil, err
		}
		return svc.SearchSources(ctx, auth, q)
	case "source.around":
		var p model.SourceAroundRequest
		if err := decode(&p); err != nil {
			return nil, err
		}
		return svc.SourceAround(ctx, auth, p)
	case "source.timeline":
		var p sourceTimelineParams
		if err := decode(&p); err != nil {
			return nil, err
		}
		q, err := p.query(zone)
		if err != nil {
			return nil, err
		}
		return svc.SourceTimeline(ctx, auth, q)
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
		p.Strategy = semanticStrategy(p.Strategy)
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
		var p evidenceSearchParams
		if err := decode(&p); err != nil {
			return nil, err
		}
		p.Strategy = semanticStrategy(p.Strategy)
		return searchEvidence(ctx, svc, auth, p.SearchEvidenceRequest, p.Quotes)
	default:
		return nil, model.ErrInvalid
	}
}

func readErrorCode(err error) string { return ownersocket.ErrorCode(err) }
