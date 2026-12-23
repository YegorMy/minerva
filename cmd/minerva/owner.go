package main

import (
	"context"
	"crypto/sha256"

	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/internal/ownersocket"
	"github.com/YegorMy/minerva/internal/ownertrace"
	"github.com/YegorMy/minerva/model"
)

type ownerListener struct {
	*net.UnixListener
	entry os.FileInfo
}

func (l *ownerListener) current() bool {
	entry, err := os.Lstat(l.Addr().String())
	return err == nil && os.SameFile(entry, l.entry)
}

func listenOwner(path string) (*ownerListener, error) {
	dir := filepath.Dir(path)
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return nil, err
	}
	if err := ownersocket.CheckDirectory(dir); err != nil {
		return nil, err
	}
	// The caller already holds the store's exclusive flock, including at restart.
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("owner socket path is occupied")
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		l.Close()
		return nil, err
	}
	entry, err := os.Lstat(path)
	if err != nil {
		l.Close()
		return nil, err
	}
	// A rotated listener must never unlink its successor when Serve returns.
	l.SetUnlinkOnClose(false)
	return &ownerListener{l, entry}, nil
}

// An explicit client config must still mean the same thing when connected to
// the owner. Compare only fingerprints; paths and credentials stay local.
func ownerConfig(o commandOptions) (http.Header, error) {
	h := make(http.Header)
	for header, path := range map[string]string{"Minerva-Project": o.projectMapPath, "Minerva-Embedding": o.embeddingConfig, "Minerva-Rerank": o.rerankConfig} {
		if path == "" {
			continue
		}
		raw, err := readLimited(path, maxMemoryFile)
		if err != nil {
			return nil, errors.New("invalid client configuration")
		}
		h.Set(header, fmt.Sprintf("%x", sha256.Sum256(raw)))
	}
	return h, nil
}

func runOwner(ctx context.Context, data string, o commandOptions, emb embed.Embedder, errOut io.Writer) error {
	opts, err := serveOptions(o, emb)
	if err != nil {
		return err
	}
	config, err := ownerConfig(o)
	if err != nil {
		return err
	}
	svc, err := minerva.Open(ctx, data, opts...)
	if err != nil {
		return err
	}
	defer svc.Close()
	path, err := ownersocket.Path(data)
	if err != nil {
		return err
	}
	l, err := listenOwner(path)
	if err != nil {
		return err
	}
	logger := log.New(errOut, "minerva: owner: ", 0)
	var poll func(context.Context)
	if o.pollEnabled() {
		worker := &ownerPoller{Logger: logger}
		if o.progress != "never" {
			worker.reportInput = pollInputLogger(logger)
		}
		poll = func(ctx context.Context) { worker.poll(ctx, svc, o, time.Now) }
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	return serveOwner(ctx, l, svc, config, o, ticker.C, poll, logger)
}

func ownerHandler(svc *minerva.Service, config http.Header, o commandOptions, logger *log.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, k := range []string{"Minerva-Project", "Minerva-Embedding", "Minerva-Rerank"} {
			if want := r.Header.Get(k); want != "" && config.Get(k) != want {
				w.WriteHeader(http.StatusConflict)
				return
			}
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/ready":
			w.Header().Set("Minerva-Rerank", config.Get("Minerva-Rerank"))
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && (r.URL.Path == "/read" || r.URL.Path == "/write"):
			var req readRequest
			if decodeReadRequest(http.MaxBytesReader(w, r.Body, maxMemoryFile), &req) != nil || req.ID <= 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), o.timeout)
			defer cancel()
			w.Header().Set("Minerva-Search", string(model.StrategyRerankV1))
			var res readResponse
			if r.URL.Path == "/write" {
				res = dispatchAgentWrite(ctx, svc, req, o)
			} else {
				if req.Method == ownersocket.CardSurfaceMethod {
					w.Header().Set(ownersocket.CardSurfaceHeader, "1")
				}
				var timing *ownertrace.Trace
				if req.Method == "evidence.search" && o.progress != "never" && logger != nil {
					ctx, timing = ownertrace.StartSearch(ctx)
				}
				res = dispatchRead(ctx, svc, overviewDefault(req, o.timeZone), o.timeZone)
				if timing != nil {
					status := res.Error
					if result, ok := res.Result.(searchOutput); ok {
						status = result.Status
					}
					if ctx.Err() != nil {
						status = readErrorCode(ctx.Err())
					}
					timing.SearchDone(logger, ownersocket.ValidRecallID(r.Header.Get(ownersocket.RecallHeader)), status)
				}
			}
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(5 * time.Second))
			_ = encode(w, res)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func serveOwner(ctx context.Context, l *ownerListener, svc *minerva.Service, config http.Header, o commandOptions, ticks <-chan time.Time, poll func(context.Context), logger *log.Logger) error {
	ctx, stop := context.WithCancel(ctx)
	server := http.Server{Handler: ownerHandler(svc, config, o, logger), ReadTimeout: 5 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	var workers sync.WaitGroup
	defer func() {
		stop()
		server.Shutdown(context.Background())
		workers.Wait()
		if l.current() {
			os.Remove(l.Addr().String())
		}
	}()
	serve := func(listener *ownerListener) <-chan error {
		done := make(chan error, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			done <- server.Serve(listener)
		}()
		return done
	}
	workers.Go(func() { svc.RunCardIndex(ctx, func(err error) { logger.Printf("card mention index: %v", err) }) })
	if o.space != "" {
		workers.Go(func() { svc.RunEvidenceVectorCache(ctx, o.space, logger.Printf) })
	}
	serving := serve(l)
	wakePoll := startOwnerPoll(ctx, &workers, poll)
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-serving:
			return err
		case <-ticks:
			if !l.current() {
				next, err := listenOwner(l.Addr().String())
				if err != nil {
					logger.Print("socket unavailable, retrying next minute")
				} else {
					l.Close()
					l = next
					serving = serve(l)
				}
			}
			wakePoll()
		}
	}
}

// A single worker owns polling. Requests during a pass coalesce into one pending pass.
func startOwnerPoll(ctx context.Context, workers *sync.WaitGroup, poll func(context.Context)) func() {
	if poll == nil {
		return func() {}
	}
	wake := make(chan struct{}, 1)
	request := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	request()
	workers.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
				if ctx.Err() == nil {
					poll(ctx)
				}
			}
		}
	})
	return request
}

type ownerClient struct{ *ownersocket.Client }

func connectOwner(ctx context.Context, data string, o commandOptions) (*ownerClient, error) {
	path, err := ownersocket.Locate(data)
	if err != nil || path == "" {
		return nil, err
	}
	config, err := ownerConfig(o)
	if err != nil {
		return nil, err
	}
	probe, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	c, err := ownersocket.Connect(probe, path, config)
	if err != nil || c == nil {
		return nil, err
	}
	return &ownerClient{c}, nil
}
func (c *ownerClient) read(ctx context.Context, req readRequest) readResponse {
	return c.Call(ctx, "/read", req, nil)
}
