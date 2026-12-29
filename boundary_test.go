package main

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInitAndStateProtection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	fatal(t, initConfig(path))
	c, e := readConfig(path)
	fatal(t, e)
	if c.Projects[0].Branch != "master" {
		t.Fatal(c)
	}
	key := filepath.Join(dir, "webhook.env")
	info, e := os.Stat(key)
	fatal(t, e)
	b, e := os.ReadFile(key)
	fatal(t, e)
	if info.Mode().Perm()&0077 != 0 || len(strings.TrimSpace(strings.TrimPrefix(string(b), "PUSHGO_WEBHOOK_SECRET="))) != 64 {
		t.Fatal("invalid secret file")
	}
	if initConfig(path) == nil {
		t.Fatal("replaced existing config")
	}
	c.State = dir
	c.Runtime = t.TempDir()
	fatal(t, os.Chmod(c.State, 0755))
	if prepareDirs(c) == nil {
		t.Fatal("accepted unrelated directory")
	}
	s, e := os.Stat(c.State)
	fatal(t, e)
	if s.Mode().Perm() != 0755 {
		t.Fatal("modified existing directory mode")
	}
	c.State = t.TempDir()
	fatal(t, prepareDirs(c))
	c.Runtime = filepath.Join(c.State, "public")
	if c.validate() == nil {
		t.Fatal("accepted overlapping state and runtime")
	}
	c.Runtime = t.TempDir()
	c.BackendHost = "untrusted.local"
	if c.validate() == nil {
		t.Fatal("accepted arbitrary backend host")
	}
}

func TestSocketSeparation(t *testing.T) {
	w := testWorker(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- listenAll(ctx, []endpoint{
			{w.cfg.hooks(), 0666, http.HandlerFunc(w.hooks)},
			{w.cfg.control(), 0600, http.HandlerFunc(w.admin)},
		})
	}()
	defer func() {
		cancel()
		if e := <-done; e != nil {
			t.Error(e)
		}
	}()
	var states []Status
	until := time.Now().Add(3 * time.Second)
	for {
		e := request(ctx, w.cfg, action{Op: "status"}, &states)
		if e == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal(e)
		}
		time.Sleep(10 * time.Millisecond)
	}
	st, e := os.Stat(w.cfg.control())
	fatal(t, e)
	if len(states) != 1 || st.Mode().Perm() != 0600 {
		t.Fatal("unsafe control socket")
	}
	const ref = "refs/heads/master"
	wrong := forward(w.cfg, secret+"x")
	if code := push(wrong, sha1, ref, "event", secret+"x"); code != 401 {
		t.Fatalf("worker failed to recheck signature: %d", code)
	}
	h := forward(w.cfg, secret)
	if code := push(h, sha1, ref, "event", secret); code != 202 {
		t.Fatal(code)
	}
	bad := httptest.NewRequest("POST", "/control", strings.NewReader(`{"Op":"pause","Name":"demo"}`))
	out := httptest.NewRecorder()
	h.ServeHTTP(out, bad)
	if out.Code != 404 {
		t.Fatal("accessible control endpoint")
	}
	res, e := unixClient(w.cfg.hooks()).Post("http://worker/control", "application/json", strings.NewReader(`{"Op":"pause","Name":"demo"}`))
	fatal(t, e)
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatal("control exposed on event socket")
	}
	fatal(t, request(ctx, w.cfg, action{Op: "status"}, &states))
	if states[0].Pending != 1 || states[0].Paused {
		t.Fatal(states)
	}
	var answer string
	fatal(t, request(ctx, w.cfg, action{Op: "pause", Name: "demo"}, &answer))
	if code := push(h, sha2, ref, "another", secret); code != 204 {
		t.Fatal(code)
	}
	if _, e = w.db.claim("demo"); e != sql.ErrNoRows {
		t.Fatal("claimed a paused job")
	}
}

func TestPushBurstAndResume(t *testing.T) {
	w, f, p := fixture(t)
	// The second SHA is newest on the remote. The late third delivery is stale.
	f.sha = sha2
	for _, sha := range []string{sha1, sha2, sha3} {
		_, e := w.db.enqueue(t.Context(), []string{p.Name}, "push", sha, sha)
		fatal(t, e)
	}
	for i := 0; i < 3; i++ {
		j, e := w.db.claim(p.Name)
		fatal(t, e)
		fatal(t, w.run(t.Context(), p, j))
	}
	st, e := w.db.status(p.Name)
	fatal(t, e)
	if st.Revision != sha2 || f.builds != 1 || st.Pending != 0 {
		t.Fatal(st)
	}
	for _, op := range []string{"pause", "resume"} {
		_, e = w.control(t.Context(), action{Op: op, Name: p.Name})
		fatal(t, e)
	}
	j, e := w.db.claim(p.Name)
	fatal(t, e)
	fatal(t, w.run(t.Context(), p, j))
	if f.builds != 1 {
		t.Fatal("resume rebuilt current SHA")
	}
}

func TestFailureWithoutPreviousRelease(t *testing.T) {
	w, f, p := fixture(t)
	f.sha = sha3
	proceed(t, w, p, "push", sha3, "failed")
	if _, e := readRoute(w.cfg, p.Name); !os.IsNotExist(e) {
		t.Fatal("failed first release kept a live route")
	}
	if _, e := w.control(t.Context(), action{Op: "rollback", Name: p.Name}); e == nil {
		t.Fatal("rollback without previous release accepted")
	}
}
