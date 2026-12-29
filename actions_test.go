package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func actionFixture(w *Worker) Project {
	p := &w.cfg.Projects[0]
	p.Actions = &ActionSource{Workflow: "deliver.yml", Audience: "https://deploy.example.org/pushgo/source/demo"}
	p.Repo = "https://github.com/example/demo.git"
	p.Dockerfile = "Dockerfile"
	return *p
}

func archiveFixture(t *testing.T, name string, kind byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	fatal(t, tw.WriteHeader(&tar.Header{Name: "Dockerfile", Typeflag: tar.TypeReg, Size: 13}))
	_, e := tw.Write([]byte("FROM scratch\n"))
	fatal(t, e)
	fatal(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: kind}))
	fatal(t, tw.Close())
	return buf.Bytes()
}

func TestSourceArchive(t *testing.T) {
	p := actionFixture(testWorker(t))
	for _, f := range []struct {
		name string
		kind byte
	}{
		{"../../out", tar.TypeReg}, {"/absolute", tar.TypeReg}, {".git/config", tar.TypeReg}, {"link", tar.TypeSymlink}, {"hard", tar.TypeLink}, {"fifo", tar.TypeFifo},
	} {
		if sourceFiles(archiveFixture(t, f.name, f.kind), p, t.TempDir()) == nil {
			t.Fatalf("accepted %s", f.name)
		}
	}
	dest := t.TempDir()
	fatal(t, sourceFiles(archiveFixture(t, "dir/file", tar.TypeReg), p, dest))
	if b, e := os.ReadFile(filepath.Join(dest, "Dockerfile")); e != nil || string(b) != "FROM scratch\n" {
		t.Fatal(e)
	}
}

// Inject a test key set to exercise the verifier's issuer, expiry and audience
// checks and the admission logic without using the live issuer.
type fixtureKeys []byte

func (b fixtureKeys) VerifySignature(context.Context, string) ([]byte, error) { return b, nil }

func TestActionDelivery(t *testing.T) {
	w := testWorker(t)
	p := actionFixture(w)
	body := archiveFixture(t, "demo.txt", tar.TypeReg)
	flow := "example/demo/.github/workflows/deliver.yml@refs/heads/master"
	claims := map[string]any{
		"iss": githubIssuer, "aud": fmt.Sprintf("%s#sha256=%x", p.Actions.Audience, sha256.Sum256(body)),
		"exp": time.Now().Add(time.Minute).Unix(), "repository": "example/demo", "repository_id": "123456789",
		"ref": "refs/heads/master", "event_name": "push", "runner_environment": "github-hosted",
		"sha": sha2, "workflow_sha": sha2, "workflow_ref": flow, "job_workflow_ref": flow, "run_number": "2", "run_id": "123",
	}
	send := func(status int) {
		t.Helper()
		b, e := json.Marshal(claims)
		fatal(t, e)
		r := httptest.NewRequest("POST", "/pushgo/source/"+p.Name, bytes.NewReader(body))
		enc := base64.RawURLEncoding.EncodeToString
		r.Header.Set("Authorization", "Bearer "+enc([]byte(`{"alg":"RS256"}`))+"."+enc(b)+".AA")
		out := httptest.NewRecorder()
		w.receiveSource(out, r, p, fixtureKeys(b))
		if out.Code != status {
			t.Fatalf("expected %d got %d: %s", status, out.Code, out.Body.String())
		}
	}
	for k, bad := range map[string]any{"iss": "wrong", "aud": p.Actions.Audience, "exp": 0, "repository_id": "23", "repository": "example/other", "event_name": "pull_request", "runner_environment": "self-hosted", "ref": "refs/heads/dev", "workflow_ref": "other", "workflow_sha": sha1, "job_workflow_ref": "foreign"} {
		saved := claims[k]
		claims[k] = bad
		send(401)
		claims[k] = saved
	}
	send(202)
	send(202)
	claims["sha"], claims["workflow_sha"] = sha1, sha1
	send(409)
	claims["run_number"], claims["run_id"] = "1", "122"
	send(200)
	rec, e := w.cfg.latest(p)
	fatal(t, e)
	if rec.SHA != sha2 || rec.Run != 2 {
		t.Fatal(rec)
	}
	all, e := w.db.jobs("WHERE project=?", p.Name)
	fatal(t, e)
	if len(all) != 1 {
		t.Fatal("duplicate jobs", len(all))
	}
	dir := w.cfg.projectRelease(p, all[0].ID)
	fatal(t, os.MkdirAll(dir, 0700))
	d := Docker{w.cfg}
	fatal(t, d.delivered(p, all[0], dir, filepath.Join(dir, "context.tar")))
	fatal(t, w.cfg.recordActive(p, all[0].ID))
	b, e := os.ReadFile(filepath.Join(w.cfg.projectDir(p), "current", "revision"))
	fatal(t, e)
	if strings.TrimSpace(string(b)) != sha2 {
		t.Fatal("wrong current")
	}
}

func TestProjectServices(t *testing.T) {
	w := testWorker(t)
	actionFixture(w)
	p := &w.cfg.Projects[0]
	p.Services = []Service{{Name: "api", Target: "api", Network: "data", EnvFile: "/etc/app/api.env"}, {Name: "worker", Target: "worker", Network: "data", EnvFile: "/etc/app/jobs.env"}}
	w.cfg.HealthTimeout = time.Minute
	fatal(t, w.cfg.validate())
	var doc struct{ Services map[string]map[string]any }
	fatal(t, json.Unmarshal(spec(*p, 5), &doc))
	if len(doc.Services) != 3 || doc.Services["app"]["env_file"] != nil || doc.Services["app"]["networks"] != nil {
		t.Fatal(doc)
	}
	for _, n := range []string{"api", "worker"} {
		s := doc.Services[n]
		if s["ports"] != nil || s["read_only"] != true || s["env_file"] == nil || s["image"] != imageFor(*p, 5, n) {
			t.Fatal(s)
		}
	}
	p.Services[1].Name = "app"
	if w.cfg.validate() == nil {
		t.Fatal("overwrote primary service")
	}
}
