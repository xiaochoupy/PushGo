package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

var version = "0.1.0-dev"

type action struct {
	Op, Name string
	ID       int64
}

func (w *Worker) admin(out http.ResponseWriter, r *http.Request) {
	var a action
	if r.Method != "POST" || r.URL.Path != "/control" || json.NewDecoder(http.MaxBytesReader(out, r.Body, 4096)).Decode(&a) != nil {
		http.Error(out, "bad request", 400)
		return
	}
	data, e := w.control(r.Context(), a)
	if e != nil {
		http.Error(out, e.Error(), 400)
		return
	}
	respond(out, 200, data)
}

func (w *Worker) control(ctx context.Context, a action) (any, error) {
	p, ok := w.cfg.project(a.Name)
	if !ok && !(a.Name == "" && (a.Op == "status" || a.Op == "logs")) {
		return nil, errors.New("unknown project")
	}
	switch a.Op {
	case "status":
		var result []Status
		for _, item := range w.cfg.Projects {
			if a.Name != "" && item.Name != a.Name {
				continue
			}
			st, e := w.db.status(item.Name)
			if e != nil {
				return nil, e
			}
			result = append(result, st)
		}
		return result, nil
	case "history":
		return w.db.jobs("WHERE project=? ORDER BY id DESC LIMIT 30", a.Name)
	case "logs":
		return w.db.logs(a.ID)
	case "pause", "resume":
		paused := a.Op == "pause"
		result, e := w.db.Exec(`UPDATE projects SET paused=? WHERE name=? AND (? OR NOT EXISTS(
 SELECT 1 FROM jobs WHERE project=? AND source='rollback' AND status IN ('queued','running','switching')))`, paused, p.Name, paused, p.Name)
		if e != nil {
			return nil, e
		}
		if n, e := result.RowsAffected(); e != nil || n == 0 {
			return nil, errors.New("rollback in progress")
		}
		if e == nil && !paused {
			_, e = w.db.enqueue(ctx, []string{p.Name}, "sync", "", "")
		}
		return fmt.Sprintf("%s paused=%t", p.Name, paused), e
	case "deploy", "rollback":
		source := "manual"
		if a.Op == "rollback" {
			source = "rollback"
		}
		return w.db.enqueue(ctx, []string{p.Name}, source, "", "")
	}
	return nil, errors.New("unknown command")
}

// A new Docker volume can be 0755. Tighten permissions only on an empty
// directory. Never chmod a populated host directory due to a config typo.
func prepareDirs(c Config) error {
	for _, dir := range []string{c.State, c.Runtime} {
		perm := os.FileMode(0755)
		if dir == c.State {
			perm = 0700
		}
		if e := os.MkdirAll(dir, perm); e != nil {
			return e
		}
		st, e := os.Lstat(dir)
		if e != nil {
			return e
		}
		if !st.IsDir() || st.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("%s must be a dedicated directory writable only by its owner", dir)
		}
		if dir == c.State && st.Mode().Perm()&0077 != 0 {
			entries, e := os.ReadDir(dir)
			if e != nil {
				return e
			}
			if len(entries) != 0 {
				return errors.New("non-empty state directory must already have mode 0700")
			}
			if e := os.Chmod(dir, 0700); e != nil {
				return e
			}
		}
	}
	return nil
}

func runWorker(ctx context.Context, c Config, secret string) error {
	if e := prepareDirs(c); e != nil {
		return e
	}
	lock, e := os.OpenFile(filepath.Join(c.State, "worker.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	defer lock.Close()
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		return errors.New("another worker owns this state directory")
	}
	url := os.Getenv("PUSHGO_FEISHU_URL")
	if e = checkFeishu(url); e != nil {
		return e
	}
	db, e := openStore(c)
	if e != nil {
		return e
	}
	defer db.Close()
	w := Worker{c, db, Docker{c}, url, secret}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	failures := make(chan error, len(c.Projects)+1)
	for _, p := range c.Projects {
		recovery, stop := context.WithTimeout(ctx, c.Timeout)
		e = w.recover(recovery, p)
		stop()
		if e != nil {
			return fmt.Errorf("recover %s: %w", p.Name, e)
		}
	}
	for _, p := range c.Projects {
		wg.Add(1)
		go func() { defer wg.Done(); failures <- w.runProject(ctx, p) }()
	}
	if url != "" {
		wg.Add(1)
		go func() { defer wg.Done(); w.notify(ctx) }()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		failures <- listenAll(ctx, []endpoint{{c.hooks(), 0666, http.HandlerFunc(w.hooks)}, {c.control(), 0600, http.HandlerFunc(w.admin)}})
	}()
	log.Printf("worker: %d projects, local control at %s", len(c.Projects), c.control())
	select {
	case <-ctx.Done():
		return nil
	case e := <-failures:
		return e
	}
}

func request(ctx context.Context, c Config, a action, data any) error {
	b, _ := json.Marshal(a)
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://local/control", bytes.NewReader(b))
	res, e := unixClient(c.control()).Do(req)
	if e != nil {
		return fmt.Errorf("cannot reach local PushGo worker: %w", e)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return errors.New(strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(res.Body).Decode(data)
}

func show(ctx context.Context, c Config, a action) error {
	tab := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	defer tab.Flush()
	switch a.Op {
	case "status":
		var states []Status
		if e := request(ctx, c, a, &states); e != nil {
			return e
		}
		fmt.Fprintln(tab, "PROJECT\tREVISION\tACTIVE\tPREVIOUS\tPAUSED\tQUEUE\tLATEST")
		for _, s := range states {
			last := "-"
			if s.Last != nil {
				last = fmt.Sprintf("#%d %s", s.Last.ID, s.Last.Status)
			}
			fmt.Fprintf(tab, "%s\t%s\t%d\t%d\t%v\t%d\t%s\n", s.Project, shortSHA(s.Revision), s.Current, s.Previous, s.Paused, s.Pending, last)
		}
	case "history":
		var jobs []Job
		if e := request(ctx, c, a, &jobs); e != nil {
			return e
		}
		fmt.Fprintln(tab, "JOB\tSOURCE\tSHA\tRELEASE\tSTATUS\tSTARTED\tDETAIL")
		for _, j := range jobs {
			start := "-"
			if j.Started != 0 {
				start = time.Unix(j.Started, 0).Format(time.RFC3339)
			}
			fmt.Fprintf(tab, "%d\t%s\t%s\t%d\t%s\t%s\t%s\n", j.ID, j.Source, shortSHA(j.SHA), j.Target, j.Status, start, j.Detail)
		}
	case "deploy", "rollback":
		var ids []int64
		if e := request(ctx, c, a, &ids); e != nil {
			return e
		}
		fmt.Printf("queued %s job %v\n", a.Name, ids)
	default:
		var text string
		if e := request(ctx, c, a, &text); e != nil {
			return e
		}
		fmt.Println(strings.TrimSpace(text))
	}
	return nil
}

func initConfig(path string) error {
	if e := os.MkdirAll(filepath.Dir(path), 0750); e != nil {
		return e
	}
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if e != nil {
		return e
	}
	if _, e = f.WriteString(example); e != nil {
		f.Close()
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	secretFile := filepath.Join(filepath.Dir(path), "webhook.env")
	f, e = os.OpenFile(secretFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(e, os.ErrExist) {
		fmt.Println("existing webhook.env left unchanged")
		return nil
	}
	if e != nil {
		return e
	}
	_, e = fmt.Fprintf(f, "PUSHGO_WEBHOOK_SECRET=%s\n", newKey())
	if e != nil {
		f.Close()
		return e
	}
	fmt.Println("created", path, "and", secretFile)
	return f.Close()
}

func doctor(ctx context.Context, c Config) error {
	for _, bin := range []string{"git", "docker"} {
		if _, e := exec.LookPath(bin); e != nil {
			return e
		}
	}
	for _, args := range [][]string{{"version", "--format", "{{.Server.Version}}"}, {"compose", "version"}, {"buildx", "version"}} {
		if _, e := command(ctx, "", nil, "docker", args...); e != nil {
			return e
		}
	}
	if len(os.Getenv("PUSHGO_WEBHOOK_SECRET")) < 32 {
		return errors.New("PUSHGO_WEBHOOK_SECRET must be at least 32 bytes")
	}
	if e := checkFeishu(os.Getenv("PUSHGO_FEISHU_URL")); e != nil {
		return e
	}
	for _, p := range c.Projects {
		if p.EnvFile != "" {
			if _, e := os.Stat(p.EnvFile); e != nil {
				return e
			}
		}
		for _, svc := range p.Services {
			if svc.EnvFile != "" {
				if _, e := os.Stat(svc.EnvFile); e != nil {
					return e
				}
			}
		}
		sub, cancel := context.WithTimeout(ctx, 25*time.Second)
		sha, e := (Docker{c}).head(sub, p)
		cancel()
		if errors.Is(e, errNoDelivery) {
			fmt.Printf("%s waiting for GitHub Actions delivery\n", p.Name)
			continue
		}
		if e != nil {
			return fmt.Errorf("%s: %w", p.Name, e)
		}
		fmt.Printf("%s %s %s OK\n", p.Name, p.Branch, shortSHA(sha))
	}
	return nil
}

func rootCmd() *cobra.Command {
	path := os.Getenv("PUSHGO_CONFIG")
	if path == "" {
		path = "/etc/pushgo/config.yaml"
	}
	root := &cobra.Command{Use: "pushgo", Short: "Single-host GitHub to Docker deployments", Version: version, SilenceUsage: true, SilenceErrors: true}
	root.CompletionOptions.DisableDefaultCmd = true
	root.AddCommand(&cobra.Command{Use: "version", Short: "Print version", Args: cobra.NoArgs, Run: func(cmd *cobra.Command, args []string) { fmt.Println("pushgo version", version) }})
	root.PersistentFlags().StringVarP(&path, "config", "c", path, "path to config.yaml")
	for _, spec := range []struct {
		use, description string
		args             cobra.PositionalArgs
	}{
		{"init", "Create configuration and webhook secret without overwriting files", cobra.NoArgs},
		{"doctor", "Check Docker, Compose and remote branches", cobra.NoArgs},
		{"serve", "Run unprivileged webhook and application gateway", cobra.NoArgs},
		{"worker", "Run local deployment worker", cobra.NoArgs},
		{"list", "List configured projects", cobra.NoArgs},
		{"status [project]", "Show active releases and pending tasks", cobra.MaximumNArgs(1)},
		{"deploy project", "Deploy the configured branch now", cobra.ExactArgs(1)},
		{"pause project", "Pause automated deployments", cobra.ExactArgs(1)},
		{"resume project", "Resume and reconcile the remote branch", cobra.ExactArgs(1)},
		{"history project", "Show last 30 jobs for a project", cobra.ExactArgs(1)},
		{"logs job-id", "Read a job's sanitized stage log", cobra.ExactArgs(1)},
		{"rollback project", "Restore the previous image and pause automation", cobra.ExactArgs(1)},
	} {
		cmd := &cobra.Command{Use: spec.use, Short: spec.description, Args: spec.args}
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			op := cmd.Name()
			ctx := cmd.Context()
			if op == "init" {
				return initConfig(path)
			}
			c, e := readConfig(path)
			if e != nil {
				return e
			}
			switch op {
			case "worker", "serve":
				secret := os.Getenv("PUSHGO_WEBHOOK_SECRET")
				if len(secret) < 32 {
					return errors.New("PUSHGO_WEBHOOK_SECRET must be at least 32 bytes")
				}
				if op == "worker" {
					return runWorker(ctx, c, secret)
				}
				return serve(ctx, c, secret)
			case "doctor":
				return doctor(ctx, c)
			case "list":
				for _, p := range c.Projects {
					fmt.Println(p.Name, p.Branch, p.Listen)
				}
				return nil
			}
			a := action{Op: op}
			if op == "logs" {
				a.ID, e = strconv.ParseInt(args[0], 10, 64)
				if e != nil || a.ID <= 0 {
					return errors.New("invalid job id")
				}
			} else if len(args) > 0 {
				a.Name = args[0]
			}
			return show(ctx, c, a)
		}
		root.AddCommand(cmd)
	}
	return root
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if e := rootCmd().ExecuteContext(ctx); e != nil {
		fmt.Fprintln(os.Stderr, "pushgo:", e)
		os.Exit(1)
	}
}
