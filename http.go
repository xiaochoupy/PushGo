package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const maxHook = 4 << 20

func respond(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func unixClient(path string) *http.Client {
	return &http.Client{Timeout: 7 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
}

func signedBody(secret string, w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.Method != "POST" || r.URL.Path != "/github" {
		http.NotFound(w, r)
		return nil, false
	}
	body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, maxHook))
	if e != nil {
		http.Error(w, "invalid or oversized payload", 413)
		return nil, false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if len(secret) < 32 || !hmac.Equal([]byte(want), []byte(r.Header.Get("X-Hub-Signature-256"))) {
		http.Error(w, "invalid signature", 401)
		return nil, false
	}
	return body, true
}

// The public process can send only signed POSTs to the event socket.
func forward(c Config, secret string) http.Handler {
	client := unixClient(c.hooks())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == "/ready" {
			conn, e := net.DialTimeout("unix", c.hooks(), 500*time.Millisecond)
			if e != nil {
				http.Error(w, "worker unavailable", 503)
				return
			}
			conn.Close()
			w.WriteHeader(204)
			return
		}
		if project, ok := actionProject(c, r); ok {
			forwardSource(w, r, client, project)
			return
		}
		body, ok := signedBody(secret, w, r)
		if !ok {
			return
		}
		req, _ := http.NewRequestWithContext(r.Context(), "POST", "http://worker/github", bytes.NewReader(body))
		for _, k := range []string{"X-GitHub-Delivery", "X-GitHub-Event", "X-Hub-Signature-256"} {
			req.Header.Set(k, r.Header.Get(k))
		}
		res, e := client.Do(req)
		if e != nil {
			http.Error(w, "worker unavailable", 503)
			return
		}
		defer res.Body.Close()
		w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
		w.WriteHeader(res.StatusCode)
		io.Copy(w, io.LimitReader(res.Body, 32768))
	})
}

func (wk *Worker) hooks(w http.ResponseWriter, r *http.Request) {
	if p, ok := actionProject(wk.cfg, r); ok {
		wk.receiveSource(w, r, p, githubKeys)
		return
	}
	b, ok := signedBody(wk.secret, w, r)
	if !ok {
		return
	}
	if r.Header.Get("X-GitHub-Event") != "push" {
		w.WriteHeader(204)
		return
	}
	id := r.Header.Get("X-GitHub-Delivery")
	var data struct {
		Repository struct{ ID int64 }
		Ref, After string
		Deleted    bool
		Sender     struct{ Login string }
		Head       struct{ Message string } `json:"head_commit"`
	}
	if !deliveryID.MatchString(id) || json.Unmarshal(b, &data) != nil || data.Repository.ID <= 0 || !revision.MatchString(data.After) {
		http.Error(w, "invalid push", 400)
		return
	}
	if data.Deleted || data.After == strings.Repeat("0", 40) {
		w.WriteHeader(204)
		return
	}
	var names []string
	for _, p := range wk.cfg.Projects {
		if p.Actions == nil && p.RepoID == data.Repository.ID && data.Ref == "refs/heads/"+p.Branch {
			names = append(names, p.Name)
		}
	}
	if len(names) == 0 {
		w.WriteHeader(204)
		return
	}
	subject, _, _ := strings.Cut(data.Head.Message, "\n")
	info := commitInfo{cardText(data.Sender.Login, 64), cardText(subject, 180)}
	ids, e := wk.db.enqueue(r.Context(), names, "push", data.After, id, info)
	if e != nil {
		http.Error(w, "queue unavailable", 503)
		return
	}
	if len(ids) == 0 {
		w.WriteHeader(204)
		return
	}
	respond(w, 202, ids)
}

func proxy(c Config, p Project) http.Handler {
	transport := &http.Transport{MaxIdleConnsPerHost: 16, IdleConnTimeout: 45 * time.Second, ResponseHeaderTimeout: 90 * time.Second, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route, e := readRoute(c, p.Name)
		if e != nil {
			http.Error(w, "no active release", 503)
			return
		}
		target := &url.URL{Scheme: "http", Host: c.backend(route.Port)}
		rp := &httputil.ReverseProxy{Transport: transport, Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(target)
			req.Out.Host = req.In.Host
			req.SetXForwarded()
			// Only a local, trusted reverse proxy should supply the outer protocol.
			if req.In.Header.Get("X-Forwarded-Proto") == "https" {
				req.Out.Header.Set("X-Forwarded-Proto", "https")
			}
		}, ModifyResponse: func(res *http.Response) error { res.Header.Set("X-PushGo-Revision", route.SHA); return nil }}
		rp.ServeHTTP(w, r)
	})
}

type endpoint struct {
	addr    string
	mode    os.FileMode
	handler http.Handler
}

func listenAll(ctx context.Context, endpoints []endpoint) error {
	var servers []*http.Server
	var wg sync.WaitGroup
	errs := make(chan error, len(endpoints))
	defer func() {
		for _, s := range servers {
			_ = s.Close()
		}
		wg.Wait()
	}()
	for _, ep := range endpoints {
		network := "tcp4"
		if ep.mode != 0 {
			network = "unix"
			if st, e := os.Lstat(ep.addr); e == nil {
				if st.Mode()&os.ModeSocket == 0 {
					return fmt.Errorf("%s is not a socket", ep.addr)
				}
				if e = os.Remove(ep.addr); e != nil {
					return e
				}
			}
		}
		l, e := net.Listen(network, ep.addr)
		if e != nil {
			return e
		}
		if ep.mode != 0 {
			if e = os.Chmod(ep.addr, ep.mode); e != nil {
				l.Close()
				return e
			}
		}
		server := &http.Server{Handler: ep.handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 55 * time.Second, MaxHeaderBytes: 64 << 10}
		if ep.mode != 0 || len(servers) == 0 {
			server.ReadTimeout = 10 * time.Second
			server.WriteTimeout = 10 * time.Second
		}
		servers = append(servers, server)
		wg.Add(1)
		go func() { defer wg.Done(); errs <- server.Serve(l) }()
	}
	select {
	case <-ctx.Done():
		return nil
	case e := <-errs:
		if errors.Is(e, http.ErrServerClosed) {
			return nil
		}
		return e
	}
}

func serve(ctx context.Context, c Config, secret string) error {
	eps := []endpoint{{c.Listen, 0, forward(c, secret)}}
	for _, p := range c.Projects {
		eps = append(eps, endpoint{p.Listen, 0, proxy(c, p)})
	}
	log.Printf("gateway: %s, %d application listeners", c.Listen, len(c.Projects))
	return listenAll(ctx, eps)
}
