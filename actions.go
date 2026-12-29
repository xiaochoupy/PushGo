package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

const githubIssuer = "https://token.actions.githubusercontent.com"
const maxSource = 8 << 20

var (
	githubKeys    = oidc.NewRemoteKeySet(oidc.ClientContext(context.Background(), &http.Client{Timeout: 5 * time.Second}), githubIssuer+"/.well-known/jwks")
	deliveryLock  sync.Mutex
	errNoDelivery = errors.New("waiting for first source delivery")
)

type actionClaims struct {
	Repository  string `json:"repository"`
	RepoID      string `json:"repository_id"`
	Ref         string `json:"ref"`
	SHA         string `json:"sha"`
	Workflow    string `json:"workflow_ref"`
	WorkflowSHA string `json:"workflow_sha"`
	JobWorkflow string `json:"job_workflow_ref"`
	Event       string `json:"event_name"`
	Actor       string `json:"actor"`
	RunNumber   string `json:"run_number"`
	RunID       string `json:"run_id"`
	Runner      string `json:"runner_environment"`
}

type sourceReceipt struct {
	SHA    string
	Digest string
	Run    int64
}

func (c Config) projectDir(p Project) string {
	return filepath.Join(c.State, "projects", p.Name)
}

func (c Config) projectRelease(p Project, id int64) string {
	if p.Actions == nil {
		return c.release(id)
	}
	return filepath.Join(c.projectDir(p), "releases", fmt.Sprint(id))
}

// A relative link remains usable from the host's physical deployment folder
// when systemd makes that folder available to the unprivileged worker.
func (c Config) recordActive(p Project, id int64) error {
	if p.Actions == nil {
		return nil
	}
	dir := c.projectDir(p)
	tmp := filepath.Join(dir, ".active-"+newKey())
	if e := os.Symlink(filepath.Join("releases", fmt.Sprint(id)), tmp); e != nil {
		return e
	}
	defer os.Remove(tmp)
	return os.Rename(tmp, filepath.Join(dir, "current"))
}

func actionProject(c Config, r *http.Request) (Project, bool) {
	if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/pushgo/source/") {
		return Project{}, false
	}
	p, ok := c.project(strings.TrimPrefix(r.URL.Path, "/pushgo/source/"))
	return p, ok && p.Actions != nil
}

func forwardSource(w http.ResponseWriter, r *http.Request, client *http.Client, p Project) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		http.Error(w, "missing identity", 401)
		return
	}
	if r.ContentLength <= 0 || r.ContentLength > maxSource {
		http.Error(w, "unsupported source size", 413)
		return
	}
	req, _ := http.NewRequestWithContext(r.Context(), "POST", "http://worker/pushgo/source/"+p.Name, http.MaxBytesReader(w, r.Body, maxSource))
	req.ContentLength = r.ContentLength
	for _, h := range []string{"Authorization", "X-PushGo-Subject"} {
		req.Header.Set(h, r.Header.Get(h))
	}
	res, e := client.Do(req)
	if e != nil {
		http.Error(w, "worker unavailable", 503)
		return
	}
	defer res.Body.Close()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
	w.WriteHeader(res.StatusCode)
	io.Copy(w, io.LimitReader(res.Body, 8192))
}

func (claims actionClaims) allowed(p Project) bool {
	repo := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(p.Repo, "https://github.com/"), "git@github.com:"), ".git")
	ref := "refs/heads/" + p.Branch
	flow := repo + "/.github/workflows/" + p.Actions.Workflow + "@" + ref
	return claims.Event == "push" && claims.Runner == "github-hosted" && claims.Ref == ref && claims.RepoID == strconv.FormatInt(p.RepoID, 10) &&
		claims.Repository == repo && claims.Workflow == flow && claims.WorkflowSHA == claims.SHA && revision.MatchString(claims.SHA) &&
		(claims.JobWorkflow == "" || claims.JobWorkflow == flow) && deliveryID.MatchString(claims.RunID)
}

// Verify the issuer, signature, expiry and exact archive-bound audience before
// reading identity claims or admitting a release. No GitHub access token is stored.
func verifyAction(ctx context.Context, p Project, auth, digest string, keys oidc.KeySet) (actionClaims, error) {
	var claims actionClaims
	raw, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || len(raw) > 16384 {
		return claims, errors.New("missing bearer token")
	}
	verifier := oidc.NewVerifier(githubIssuer, keys, &oidc.Config{
		ClientID: p.Actions.Audience + "#sha256=" + digest, SupportedSigningAlgs: []string{oidc.RS256},
	})
	token, e := verifier.Verify(ctx, raw)
	if e != nil {
		return claims, errors.New("token verification failed")
	}
	if token.Claims(&claims) != nil || !claims.allowed(p) {
		return claims, errors.New("repository, branch, runner or workflow mismatch")
	}
	return claims, nil
}

func (c Config) latest(p Project) (sourceReceipt, error) {
	var rec sourceReceipt
	b, e := os.ReadFile(filepath.Join(c.projectDir(p), "latest.json"))
	if os.IsNotExist(e) {
		return rec, errNoDelivery
	}
	if e != nil {
		return rec, e
	}
	if json.Unmarshal(b, &rec) != nil || !revision.MatchString(rec.SHA) || len(rec.Digest) != 64 || rec.Run < 1 {
		return rec, errors.New("invalid local source receipt")
	}
	return rec, nil
}

func (wk *Worker) receiveSource(w http.ResponseWriter, r *http.Request, p Project, keys oidc.KeySet) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		http.Error(w, "missing identity", 401)
		return
	}
	data, e := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSource))
	if e != nil || len(data) == 0 {
		http.Error(w, "invalid source", 413)
		return
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	claims, e := verifyAction(r.Context(), p, r.Header.Get("Authorization"), digest, keys)
	if e != nil {
		log.Printf("%s delivery: %s", p.Name, e)
		http.Error(w, "identity rejected", 401)
		return
	}
	run, e := strconv.ParseInt(claims.RunNumber, 10, 64)
	if e != nil || run <= 0 {
		http.Error(w, "invalid run", 400)
		return
	}
	if e = sourceFiles(data, p, ""); e != nil {
		http.Error(w, "invalid source archive", 400)
		return
	}
	title, _ := base64.StdEncoding.DecodeString(r.Header.Get("X-PushGo-Subject"))
	info := commitInfo{cardText(claims.Actor, 64), cardText(string(title), 180)}
	rec := sourceReceipt{claims.SHA, digest, run}
	deliveryLock.Lock()
	defer deliveryLock.Unlock()
	prev, e := wk.cfg.latest(p)
	if e != nil && !errors.Is(e, errNoDelivery) {
		http.Error(w, "receipt unavailable", 503)
		return
	}
	if run < prev.Run {
		respond(w, 200, map[string]bool{"superseded": true})
		return
	}
	if run == prev.Run && rec != prev {
		http.Error(w, "run already accepted", 409)
		return
	}
	dir := wk.cfg.projectDir(p)
	if e = os.MkdirAll(dir, 0700); e == nil {
		e = atomicFile(filepath.Join(dir, rec.SHA+".tar"), data, 0600)
	}
	if e == nil {
		b, _ := json.Marshal(rec)
		e = atomicFile(filepath.Join(dir, "latest.json"), b, 0600)
	}
	if e != nil {
		http.Error(w, "source storage unavailable", 503)
		return
	}
	if prev.SHA != "" && prev.SHA != rec.SHA {
		_ = os.Remove(filepath.Join(dir, prev.SHA+".tar"))
	}
	ids, e := wk.db.enqueue(r.Context(), []string{p.Name}, "push", rec.SHA, "actions-"+claims.RunID, info)
	if e != nil {
		http.Error(w, "queue unavailable", 503)
		return
	}
	respond(w, 202, map[string]any{"project": p.Name, "sha": rec.SHA, "jobs": ids})
}

// Only regular source files and directories from an uncompressed git archive.
// Never follow repository symlinks or restore owner, group or special modes.
func sourceFiles(data []byte, p Project, dest string) error {
	var root *os.Root
	if dest != "" {
		if e := os.MkdirAll(dest, 0700); e != nil {
			return e
		}
		var e error
		root, e = os.OpenRoot(dest)
		if e != nil {
			return e
		}
		defer root.Close()
	}
	reader := tar.NewReader(bytes.NewReader(data))
	found := false
	var total int64
	for count := 0; ; count++ {
		h, e := reader.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return e
		}
		if count >= 5000 || h.Size < 0 || h.Size > maxSource-total {
			return errors.New("source archive too large")
		}
		total += h.Size
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := strings.TrimSuffix(h.Name, "/")
		if !filepath.IsLocal(name) || name == "." || filepath.Clean(name) != name || name == ".git" || strings.HasPrefix(name, ".git/") {
			return errors.New("invalid archive member")
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return errors.New("only regular files are supported")
		}
		if name == p.Dockerfile {
			found = true
		}
		if root == nil {
			continue
		}
		if e = root.MkdirAll(filepath.Dir(name), 0700); e != nil {
			return e
		}
		mode := os.FileMode(0600)
		if h.Mode&0111 != 0 {
			mode = 0700
		}
		out, e := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if e != nil {
			return e
		}
		_, e = io.CopyN(out, reader, h.Size)
		closeErr := out.Close()
		if e != nil {
			return e
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if !found {
		return errors.New("missing Dockerfile")
	}
	return nil
}

func (d Docker) delivered(p Project, j Job, dir, tarPath string) error {
	deliveryLock.Lock()
	rec, e := d.c.latest(p)
	if e != nil || rec.SHA != j.SHA {
		deliveryLock.Unlock()
		return errStale
	}
	b, e := os.ReadFile(filepath.Join(d.c.projectDir(p), j.SHA+".tar"))
	deliveryLock.Unlock()
	if e != nil || fmt.Sprintf("%x", sha256.Sum256(b)) != rec.Digest {
		return errors.New("source checksum mismatch")
	}
	if e = sourceFiles(b, p, filepath.Join(dir, "src")); e != nil {
		return e
	}
	if e = atomicFile(filepath.Join(dir, "revision"), []byte(j.SHA+"\n"), 0600); e != nil {
		return e
	}
	return atomicFile(tarPath, b, 0600)
}
