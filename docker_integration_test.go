//go:build integration

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Run only against a local, disposable Docker test environment. The temporary
// Git adapter redirects one exact fixture URL to a private local repository.
func TestDockerLifecycle(t *testing.T) {
	if os.Getenv("PUSHGO_INTEGRATION") != "1" {
		t.Skip("set PUSHGO_INTEGRATION=1 to build and run temporary containers")
	}
	git, err := exec.LookPath("git")
	fatal(t, err)
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := t.TempDir()
	gitCmd := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), git, args...)
		cmd.Dir = repo
		out, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("fixture git: %s %v", out, e)
		}
		return strings.TrimSpace(string(out))
	}
	gitCmd("init", "-q", "-b", "master")
	dockerfile := "FROM nginx:1.28-alpine AS test\nCOPY index.html /tmp/page\nRUN test -s /tmp/page\nFROM nginx:1.28-alpine\nCOPY --from=test /tmp/page /usr/share/nginx/html/index.html\n"
	fatal(t, os.WriteFile(filepath.Join(repo, "Dockerfile"), []byte(dockerfile), 0600))
	commit := func(value string) string {
		fatal(t, os.WriteFile(filepath.Join(repo, "index.html"), []byte(value), 0600))
		gitCmd("add", "Dockerfile", "index.html")
		gitCmd("-c", "user.name=Fixture", "-c", "user.email=test@example.invalid", "commit", "-qm", value)
		return gitCmd("rev-parse", "HEAD")
	}
	c := testConfig(t)
	c.HealthTimeout = 12 * time.Second
	if os.Getenv("PUSHGO_TEST_DESKTOP") == "1" {
		c.BackendHost = "host.docker.internal"
	}
	p := c.Projects[0]
	p.Name = "smoke-" + newKey()[:12]
	p.TestTarget = "test"
	p.Port = 80
	p.Health = "/"
	gate := httptest.NewServer(proxy(c, p))
	defer gate.Close()
	p.Listen = gate.Listener.Addr().String()
	c.Projects[0] = p
	// The production binary always restricts Git to HTTPS/SSH.
	shim := fmt.Sprintf("#!/bin/sh\nexport GIT_ALLOW_PROTOCOL=file\nexec %q -c %q \"$@\"\n", git, "url.file://"+repo+".insteadOf="+p.Repo)
	fatal(t, os.WriteFile(filepath.Join(home, "git"), []byte(shim), 0700))
	t.Setenv("PATH", home+":"+os.Getenv("PATH"))
	db, err := openStore(c)
	fatal(t, err)
	defer db.Close()
	d := Docker{c}
	w := &Worker{cfg: c, db: db, secret: secret, engine: d}
	t.Log("temporary project", p.Name)
	defer func() {
		// Release IDs 1 and 2 are unique to this test's temporary SQLite database.
		for _, id := range []int64{1, 2} {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			if _, err := os.Stat(filepath.Join(c.release(id), "compose.json")); err == nil {
				if e := d.down(ctx, p, id); e != nil {
					t.Error(e)
				}
			}
			if _, err := os.Stat(filepath.Join(c.release(id), "image.id")); err == nil {
				if e := d.prune(ctx, p, id); e != nil {
					t.Error(e)
				}
			}
			cancel()
		}
	}()
	testRelease := func(sha, body string, rollback bool) {
		t.Helper()
		if rollback {
			_, e := w.control(t.Context(), action{Op: "rollback", Name: p.Name})
			fatal(t, e)
		} else {
			if code := push(http.HandlerFunc(w.hooks), sha, "refs/heads/master", newKey(), secret); code != 202 {
				t.Fatalf("hook status %d", code)
			}
		}
		j, e := db.claim(p.Name)
		fatal(t, e)
		fatal(t, w.run(t.Context(), p, j))
		logs, e := db.logs(j.ID)
		fatal(t, e)
		t.Log(logs)
		st, e := db.status(p.Name)
		fatal(t, e)
		if st.Revision != sha || st.Last.Status != "success" || st.Paused != rollback {
			t.Fatal(st.Last)
		}
		res, e := http.Get(gate.URL)
		fatal(t, e)
		defer res.Body.Close()
		b, e := io.ReadAll(res.Body)
		fatal(t, e)
		if res.StatusCode != 200 || string(b) != body || res.Header.Get("X-PushGo-Revision") != sha {
			t.Fatalf("release %d: got HTTP %d %q", j.ID, res.StatusCode, b)
		}
	}
	first := commit("first")
	testRelease(first, "first", false)
	testRelease(commit("second"), "second", false)
	testRelease(first, "first", true)
}
