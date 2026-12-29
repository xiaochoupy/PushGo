package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The host exposes typed operations only. There is no shell command from the webhook.
type Engine interface {
	head(context.Context, Project) (string, error)
	build(context.Context, Project, Job, func(string)) error
	up(context.Context, Project, int64) (int, error)
	down(context.Context, Project, int64) error
	prune(context.Context, Project, int64) error
}

type Docker struct{ c Config }

func command(ctx context.Context, dir string, stdin io.Reader, tool string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Dir = dir
	cmd.Stdin = stdin
	for _, k := range []string{"PATH", "HOME", "LANG", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	if tool == "git" {
		cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_ALLOW_PROTOCOL=https:ssh")
		if agent := os.Getenv("SSH_AUTH_SOCK"); agent != "" {
			cmd.Env = append(cmd.Env, "SSH_AUTH_SOCK="+agent)
		}
	} else {
		cmd.Env = append(cmd.Env, "COMPOSE_DISABLE_ENV_FILE=1")
		if h := os.Getenv("DOCKER_HOST"); strings.HasPrefix(h, "unix://") {
			cmd.Env = append(cmd.Env, "DOCKER_HOST="+h)
		}
	}
	cmd.WaitDelay = 3 * time.Second
	// Build output can contain secrets. Only use stdout of specific query operations.
	var out strings.Builder
	queryPort := args[0] == "compose" && len(args) >= 3 && args[len(args)-3] == "port"
	if tool == "git" && args[0] == "ls-remote" || tool == "docker" && (args[0] == "image" || queryPort) {
		cmd.Stdout = &out
	}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%s %s: %w", tool, args[0], err)
	}
	return strings.TrimSpace(out.String()), nil
}

func gitRetry(ctx context.Context, dir string, args ...string) (out string, e error) {
	for i := 0; i < 3; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(i) * time.Second):
			}
		}
		out, e = command(ctx, dir, nil, "git", args...)
		if e == nil {
			return
		}
	}
	return
}

func (d Docker) head(ctx context.Context, p Project) (string, error) {
	s, e := gitRetry(ctx, "", "ls-remote", "--exit-code", "--refs", p.Repo, "refs/heads/"+p.Branch)
	if e != nil {
		return "", e
	}
	f := strings.Fields(s)
	if len(f) != 2 || !revision.MatchString(f[0]) || f[1] != "refs/heads/"+p.Branch {
		return "", errors.New("unexpected remote branch")
	}
	return f[0], nil
}

func projectID(p Project, id int64) string { return fmt.Sprintf("pushgo-%s-%d", p.Name, id) }
func imageName(p Project, id int64) string { return fmt.Sprintf("pushgo-local/%s:r%d", p.Name, id) }

func spec(p Project, id int64) []byte {
	app := map[string]any{
		"image": imageName(p, id), "ports": []string{fmt.Sprintf("127.0.0.1::%d", p.Port)},
		"restart": "unless-stopped", "security_opt": []string{"no-new-privileges:true"},
		"init": true,
	}
	if p.EnvFile != "" {
		app["env_file"] = []string{p.EnvFile}
	}
	stack := map[string]any{"services": map[string]any{"app": app}}
	if p.Network != "" {
		app["networks"] = []string{"default", "data"}
		stack["networks"] = map[string]any{"default": map[string]any{}, "data": map[string]any{"name": p.Network, "external": true}}
	}
	b, _ := json.Marshal(stack)
	return b
}

func (d Docker) build(ctx context.Context, p Project, j Job, note func(string)) error {
	dir := d.c.release(j.ID)
	if e := os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	repo := filepath.Join(d.c.State, "git", p.Name)
	if e := os.MkdirAll(repo, 0700); e != nil {
		return e
	}
	if _, e := command(ctx, repo, nil, "git", "init", "--bare", "--quiet"); e != nil {
		return e
	}
	note("fetch " + j.SHA)
	if _, e := gitRetry(ctx, repo, "fetch", "--no-tags", "--depth=1", p.Repo, "refs/heads/"+p.Branch); e != nil {
		return e
	}
	fetched, e := os.ReadFile(filepath.Join(repo, "FETCH_HEAD"))
	if e != nil || !strings.HasPrefix(string(fetched), j.SHA+"\t") {
		return errStale
	}
	tar := filepath.Join(dir, "context.tar")
	defer os.Remove(tar)
	if _, e = command(ctx, repo, nil, "git", "archive", "--format=tar", "--output="+tar, j.SHA); e != nil {
		return e
	}
	build := func(flags ...string) error {
		r, e := os.Open(tar)
		if e != nil {
			return e
		}
		defer r.Close()
		args := []string{"build", "-f", p.Dockerfile}
		args = append(args, flags...)
		_, e = command(ctx, dir, r, "docker", append(args, "-")...)
		return e
	}
	if p.TestTarget != "" {
		note("test target " + p.TestTarget)
		if e = build("--target", p.TestTarget); e != nil {
			return fmt.Errorf("test: %w", e)
		}
	}
	image := imageName(p, j.ID)
	note("build " + image)
	if e = build("--load", "--label", "org.opencontainers.image.revision="+j.SHA, "--tag", image); e != nil {
		return fmt.Errorf("build: %w", e)
	}
	digest, e := command(ctx, dir, nil, "docker", "image", "inspect", "--format", "{{.Id}}", image)
	if e != nil {
		return e
	}
	if !strings.HasPrefix(digest, "sha256:") || len(digest) != 71 {
		return errors.New("could not verify image ID")
	}
	note("image " + digest)
	if e = atomicFile(filepath.Join(dir, "image.id"), []byte(digest), 0600); e != nil {
		return e
	}
	return atomicFile(filepath.Join(dir, "compose.json"), spec(p, j.ID), 0600)
}

func (d Docker) compose(ctx context.Context, p Project, id int64, args ...string) (string, error) {
	dir := d.c.release(id)
	flags := []string{"compose", "-p", projectID(p, id), "-f", "compose.json"}
	return command(ctx, dir, nil, "docker", append(flags, args...)...)
}

func (d Docker) up(ctx context.Context, p Project, id int64) (int, error) {
	dir := d.c.release(id)
	digest, e := os.ReadFile(filepath.Join(dir, "image.id"))
	if e != nil {
		return 0, e
	}
	actual, e := command(ctx, dir, nil, "docker", "image", "inspect", "--format", "{{.Id}}", imageName(p, id))
	if e != nil || actual != string(digest) {
		return 0, errors.New("missing or changed image, refusing release")
	}
	if _, e = d.compose(ctx, p, id, "up", "-d", "--no-recreate", "--no-build", "--pull", "never", "--wait", "--wait-timeout", strconv.Itoa(int(d.c.HealthTimeout.Seconds()))); e != nil {
		return 0, e
	}
	out, e := d.compose(ctx, p, id, "port", "app", strconv.Itoa(p.Port))
	if e != nil {
		return 0, e
	}
	host, s, e := net.SplitHostPort(out)
	if e != nil || host != "127.0.0.1" {
		return 0, errors.New("unexpected backend address")
	}
	port, e := strconv.Atoi(s)
	if e != nil || port <= 0 || port > 65535 {
		return 0, errors.New("invalid backend port")
	}
	return port, nil
}

func (d Docker) down(ctx context.Context, p Project, id int64) error {
	_, e := d.compose(ctx, p, id, "down", "--timeout", "15")
	return e
}

func (d Docker) prune(ctx context.Context, p Project, id int64) error {
	if _, e := os.Stat(filepath.Join(d.c.release(id), "image.id")); e == nil {
		if _, e = command(ctx, d.c.State, nil, "docker", "image", "rm", imageName(p, id)); e != nil {
			return e
		}
	}
	// Only release folders produced by PushGo are eligible.
	return os.RemoveAll(d.c.release(id))
}
