package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"aluna/minerva"
	"aluna/minerva/embed"
	"aluna/minerva/model"
)

// Directory identity keeps the Unix address short even for deeply nested stores
// and gives relative and absolute paths to the same store the same endpoint.
func ownerSocket(data string) (string, error) {
	info, err := os.Lstat(data)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("invalid store directory")
	}
	stat := info.Sys().(*syscall.Stat_t)
	return filepath.Join("/tmp", fmt.Sprintf("minerva-%d", os.Getuid()), fmt.Sprintf("%x-%x.sock", stat.Dev, stat.Ino)), nil
}

func checkOwnerDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return errors.New("owner socket directory must be private")
	}
	return nil
}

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
	if err := checkOwnerDir(dir); err != nil {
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
	path, err := ownerSocket(data)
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
		var report func(string, string, string)
		if o.progress != "never" {
			report = pollInputLogger(logger)
		}
		poll = func(ctx context.Context) { pollOwner(ctx, svc, o, logger, report) }
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	return serveOwner(ctx, l, svc, config, o, ticker.C, poll, logger)
}

func ownerHandler(svc *minerva.Service, config http.Header, o commandOptions) http.Handler {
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
				res = dispatchAgentWrite(ctx, svc, req)
			} else {
				res = dispatchRead(ctx, svc, overviewDefault(req, o.timeZone))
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
	server := http.Server{Handler: ownerHandler(svc, config, o), ReadTimeout: 5 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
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

type ownerClient struct {
	http   *http.Client
	config http.Header
}

func connectOwner(ctx context.Context, data string, o commandOptions) (*ownerClient, error) {
	path, err := ownerSocket(data)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err = os.Lstat(path); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if err := checkOwnerDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	config, err := ownerConfig(o)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{}
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dialer.DialContext(ctx, "unix", path) }}
	c := &ownerClient{http: &http.Client{Transport: tr}, config: config}
	probe, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	res, err := c.request(probe, http.MethodGet, "/ready", nil)
	if err != nil {
		tr.CloseIdleConnections()
		if errors.Is(err, syscall.ECONNREFUSED) || os.IsNotExist(err) || errors.Is(err, syscall.ENOENT) {
			return nil, nil
		}
		return nil, errors.New("cannot connect to store owner")
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent || (config.Get("Minerva-Rerank") != "" && res.Header.Get("Minerva-Rerank") != config.Get("Minerva-Rerank")) {
		tr.CloseIdleConnections()
		return nil, errors.New("store owner configuration does not match this client")
	}
	return c, nil
}

func (c *ownerClient) request(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://minerva"+path, body)
	if err != nil {
		return nil, err
	}
	req.Header = c.config.Clone()
	return c.http.Do(req)
}

func (c *ownerClient) read(ctx context.Context, req readRequest) readResponse {
	return c.call(ctx, "/read", req)
}

func (c *ownerClient) call(ctx context.Context, path string, req readRequest) readResponse {
	fail := readResponse{ID: req.ID, Error: "failed"}
	raw, err := json.Marshal(req)
	if err != nil {
		return fail
	}
	res, err := c.request(ctx, http.MethodPost, path, bytes.NewReader(raw))
	if err != nil {
		if ctx.Err() != nil {
			fail.Error = readErrorCode(ctx.Err())
		}
		return fail
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusConflict {
		fail.Error = "conflict"
		return fail
	}
	if res.StatusCode != http.StatusOK {
		return fail
	}
	// Older owners silently select dense-only for auto; never return that as a product search.
	if (req.Method == "evidence.search" || req.Method == "memory.recall") && res.Header.Get("Minerva-Search") != string(model.StrategyRerankV1) {
		fail.Error = "incompatible_owner"
		return fail
	}
	var out readResponse
	dec := json.NewDecoder(res.Body)
	dec.UseNumber()
	if dec.Decode(&out) != nil || out.ID != req.ID {
		return fail
	}
	return out
}
