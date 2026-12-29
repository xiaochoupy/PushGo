package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const secret = "test-key-do-not-use-in-production-1234"
const sha1 = "1111111111111111111111111111111111111111"
const sha2 = "2222222222222222222222222222222222222222"
const sha3 = "3333333333333333333333333333333333333333"

func fatal(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}

func testConfig(t *testing.T) Config {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	fatal(t, os.WriteFile(cfgPath, []byte(example), 0600))
	c, e := readConfig(cfgPath)
	fatal(t, e)
	c.State = t.TempDir()
	c.Runtime = t.TempDir()
	c.HealthTimeout = 100 * time.Millisecond
	return c
}

func testWorker(t *testing.T) *Worker {
	t.Helper()
	c := testConfig(t)
	db, e := openStore(c)
	fatal(t, e)
	t.Cleanup(func() { db.Close() })
	return &Worker{cfg: c, db: db, secret: secret}
}

func TestGuardrails(t *testing.T) {
	for _, change := range []func(*Project){
		func(p *Project) { p.Listen = "0.0.0.0:8081" },
		func(p *Project) { p.Dockerfile = "../../Dockerfile" },
		func(p *Project) { p.Repo = "https://user:password@github.com/user/test.git" },
		func(p *Project) { p.Branch = "--upload-pack=x" },
		func(p *Project) { p.Health = "//external.example.com" },
	} {
		c := testConfig(t)
		change(&c.Projects[0])
		if c.validate() == nil {
			t.Fatal("unsafe config accepted")
		}
	}
	if checkFeishu("https://open.feishu.cn.example.org/hook") == nil {
		t.Fatal("unsafe Feishu endpoint")
	}
	c := testConfig(t)
	cfg := string(spec(c.Projects[0], 7))
	if !strings.Contains(cfg, "127.0.0.1::8080") || strings.Contains(cfg, "privileged") || strings.Contains(cfg, "volumes") {
		t.Fatal(cfg)
	}
}

func push(h http.Handler, sha, ref, id, key string) int {
	body := fmt.Sprintf(`{"repository":{"id":123456789},"after":"%s","ref":"%s"}`, sha, ref)
	r := httptest.NewRequest("POST", "/github", strings.NewReader(body))
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(body))
	r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	r.Header.Set("X-GitHub-Event", "push")
	r.Header.Set("X-GitHub-Delivery", id)
	out := httptest.NewRecorder()
	h.ServeHTTP(out, r)
	return out.Code
}

func TestWebhookAndRestart(t *testing.T) {
	w := testWorker(t)
	h := http.HandlerFunc(w.hooks)
	for _, tc := range []struct {
		ref, id, key string
		status       int
	}{
		{"master", "bad", "bad", 401}, {"main", "ignore", secret, 204}, {"master", "evt", secret, 202}, {"master", "evt", secret, 202}, {"master", "different", secret, 202},
	} {
		if n := push(h, sha1, "refs/heads/"+tc.ref, tc.id, tc.key); n != tc.status {
			t.Fatalf("%s: %d", tc.id, n)
		}
	}
	st, e := w.db.status("demo")
	fatal(t, e)
	if st.Pending != 1 {
		t.Fatalf("dedup failed %+v", st)
	}
	fatal(t, w.db.Close())
	db, e := openStore(w.cfg)
	fatal(t, e)
	defer db.Close()
	j, e := db.claim("demo")
	fatal(t, e)
	if j.SHA != sha1 {
		t.Fatal(j)
	}
	if _, e = db.claim("demo"); e != sql.ErrNoRows {
		t.Fatal("double claim", e)
	}
}

type fakeEngine struct {
	sha     string
	fail    bool
	port    int
	builds  int
	stopped []int64
}

func (f *fakeEngine) head(context.Context, Project) (string, error) { return f.sha, nil }

func (f *fakeEngine) build(context.Context, Project, Job, func(string)) error {
	f.builds++
	if f.fail {
		return errors.New("build failed")
	}
	return nil
}
func (f *fakeEngine) up(context.Context, Project, int64) (int, error) { return f.port, nil }

func (f *fakeEngine) down(_ context.Context, _ Project, id int64) error {
	f.stopped = append(f.stopped, id)
	return nil
}
func (f *fakeEngine) prune(context.Context, Project, int64) error { return nil }

func fixture(t *testing.T) (*Worker, *fakeEngine, Project) {
	w := testWorker(t)
	f := &fakeEngine{sha: sha1}
	w.engine = f
	srv := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) { out.WriteHeader(200) }))
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	f.port, _ = strconv.Atoi(port)
	p := w.cfg.Projects[0]
	gate := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		route, _ := readRoute(w.cfg, p.Name)
		if route.SHA == sha3 {
			out.WriteHeader(503)
			return
		}
		proxy(w.cfg, p).ServeHTTP(out, r)
	}))
	t.Cleanup(gate.Close)
	p.Listen = gate.Listener.Addr().String()
	w.cfg.Projects[0] = p
	return w, f, p
}

func proceed(t *testing.T, w *Worker, p Project, kind, sha, want string) Job {
	t.Helper()
	_, e := w.db.enqueue(t.Context(), []string{p.Name}, kind, sha, "")
	fatal(t, e)
	j, e := w.db.claim(p.Name)
	fatal(t, e)
	fatal(t, w.run(t.Context(), p, j))
	jobs, e := w.db.jobs("WHERE id=?", j.ID)
	fatal(t, e)
	if jobs[0].Status != want {
		t.Fatalf("expected %s, got %+v", want, jobs[0])
	}
	return jobs[0]
}

func TestReleasesAndRollback(t *testing.T) {
	w, f, p := fixture(t)
	a := proceed(t, w, p, "push", sha1, "success")
	f.sha = sha2
	f.fail = true
	proceed(t, w, p, "push", sha2, "failed")
	fatal(t, w.sync(t.Context(), p))
	st, e := w.db.status(p.Name)
	fatal(t, e)
	if st.Current != a.ID || st.Pending != 0 {
		t.Fatal(st)
	}
	f.fail = false
	b := proceed(t, w, p, "manual", "", "success")
	f.sha = sha3
	proceed(t, w, p, "push", sha3, "rolled_back")
	r, e := readRoute(w.cfg, p.Name)
	fatal(t, e)
	if r.Release != b.ID || r.SHA != sha2 {
		t.Fatal(r)
	}
	before := f.builds
	proceed(t, w, p, "rollback", "", "success")
	st, e = w.db.status(p.Name)
	fatal(t, e)
	if st.Current != a.ID || !st.Paused || st.Previous != b.ID || before != f.builds {
		t.Fatal(st)
	}
	fatal(t, w.sync(t.Context(), p))
	if _, e = w.db.claim(p.Name); e != sql.ErrNoRows {
		t.Fatal("auto-deploy after rollback")
	}
}

func TestStaleAndRecovery(t *testing.T) {
	w, f, p := fixture(t)
	proceed(t, w, p, "push", sha2, "superseded")
	if f.builds != 0 {
		t.Fatal("stale commit built")
	}
	j := proceed(t, w, p, "push", sha1, "success")
	_, e := w.db.enqueue(t.Context(), []string{p.Name}, "manual", "", "")
	fatal(t, e)
	_, e = w.db.claim(p.Name)
	fatal(t, e)
	fatal(t, os.Remove(w.cfg.route(p.Name)))
	fatal(t, w.recover(t.Context(), p))
	r, e := readRoute(w.cfg, p.Name)
	fatal(t, e)
	if r.Release != j.ID {
		t.Fatal(r)
	}
	st, e := w.db.status(p.Name)
	fatal(t, e)
	if st.Last.Status != "failed" || st.Current != j.ID {
		t.Fatal(st)
	}
}

func TestNotificationRetryDoesNotRedeploy(t *testing.T) {
	w, f, p := fixture(t)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		calls++
		var msg map[string]any
		if json.NewDecoder(r.Body).Decode(&msg) != nil || msg["msg_type"] != "interactive" || msg["card"] == nil {
			t.Error("invalid notification")
		}
		if calls == 1 {
			fmt.Fprintln(out, `{"code":999}`)
		} else {
			fmt.Fprintln(out, `{"code":0}`)
		}
	}))
	defer srv.Close()
	w.feishu = srv.URL
	j := proceed(t, w, p, "push", sha1, "success")
	fatal(t, w.sendDue(t.Context()))
	var when int64
	fatal(t, w.db.QueryRow("SELECT notify_at FROM jobs WHERE id=?", j.ID).Scan(&when))
	if when == 0 {
		t.Fatal("notification not rescheduled")
	}
	_, e := w.db.Exec("UPDATE jobs SET notify_at=1")
	fatal(t, e)
	fatal(t, w.sendDue(t.Context()))
	fatal(t, w.sendDue(t.Context()))
	if calls != 2 || f.builds != 1 {
		t.Fail()
	}
}
