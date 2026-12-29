package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"
)

var errStale = errors.New("remote branch moved")

type Route struct {
	Release int64
	SHA     string
	Port    int
}

type Worker struct {
	cfg    Config
	db     Store
	engine Engine
	feishu string
	secret string
}

func readRoute(c Config, name string) (r Route, err error) {
	b, e := os.ReadFile(c.route(name))
	if e != nil {
		return r, e
	}
	if e = json.Unmarshal(b, &r); e != nil || r.Release < 1 || r.Port < 1 || r.Port > 65535 || !revision.MatchString(r.SHA) {
		return r, errors.New("invalid route")
	}
	return r, nil
}

func writeRoute(c Config, name string, r Route) error {
	if r.Release == 0 {
		e := os.Remove(c.route(name))
		if os.IsNotExist(e) {
			return nil
		}
		return e
	}
	b, _ := json.Marshal(r)
	return atomicFile(c.route(name), b, 0644)
}

func (c Config) backend(port int) string {
	host := c.BackendHost
	if host == "" {
		host = "127.0.0.1"
	}
	return host + ":" + strconv.Itoa(port)
}

var probeClient = &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func health(ctx context.Context, host, path, expected string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		req, e := http.NewRequestWithContext(ctx, "GET", "http://"+host+path, nil)
		if e != nil {
			return e
		}
		res, e := probeClient.Do(req)
		if e == nil {
			io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
			res.Body.Close()
			if res.StatusCode >= 200 && res.StatusCode < 300 && (expected == "" || res.Header.Get("X-PushGo-Revision") == expected) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("health check failed")
		case <-time.After(400 * time.Millisecond):
		}
	}
}

func (w *Worker) sync(ctx context.Context, p Project) error {
	st, e := w.db.status(p.Name)
	if e != nil || st.Paused {
		return e
	}
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	sha, e := w.engine.head(ctx, p)
	if errors.Is(e, errNoDelivery) {
		return nil
	}
	if e != nil {
		return e
	}
	if sha != st.Revision {
		_, e = w.db.enqueue(ctx, []string{p.Name}, "sync", sha, "")
	}
	return e
}

func (w *Worker) runProject(ctx context.Context, p Project) error {
	interval := w.cfg.Reconcile
	next := time.Now().Add(interval)
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		if interval > 0 && time.Now().After(next) {
			if err := w.sync(ctx, p); err != nil {
				log.Printf("%s reconciliation failed: %v", p.Name, err)
			}
			next = time.Now().Add(interval)
		}
		j, e := w.db.claim(p.Name)
		if e == sql.ErrNoRows {
			continue
		}
		if e != nil {
			return e
		}
		if e = w.run(ctx, p, j); e != nil {
			return e
		}
	}
}

func (w *Worker) stop(p Project, id, job int64) {
	if id <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if e := w.engine.down(ctx, p, id); e != nil {
		w.db.note(job, fmt.Sprintf("cleanup of release %d failed: %v", id, e))
	}
}

func (w *Worker) cleanup(p Project, job int64) {
	// Never delete another project's releases, active images or rollback target.
	rows, err := w.db.jobs(`WHERE project=? AND id=target AND status IN ('success','superseded','failed','rolled_back') AND id NOT IN
 (SELECT current FROM projects UNION SELECT previous FROM projects)
 AND id NOT IN (SELECT id FROM jobs WHERE project=? AND id=target AND status='success' ORDER BY id DESC LIMIT ?)
 ORDER BY id DESC`, p.Name, p.Name, w.cfg.Keep)
	if err != nil {
		return
	}
	for _, r := range rows {
		if _, e := os.Stat(w.cfg.projectRelease(p, r.ID)); e != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		if e := w.engine.prune(ctx, p, r.ID); e != nil {
			w.db.note(job, fmt.Sprintf("release %d cleanup deferred", r.ID))
		}
		cancel()
	}
}

func (w *Worker) run(parent context.Context, p Project, j Job) error {
	ctx, cancel := context.WithTimeout(parent, w.cfg.Timeout)
	defer cancel()
	st, e := w.db.status(p.Name)
	if e != nil {
		return e
	}
	var prev Route
	if st.Current != 0 {
		prev, e = readRoute(w.cfg, p.Name)
		if e != nil || prev.Release != st.Current || prev.SHA != st.Revision {
			return w.db.finish(j, "rollback_failed", "live route does not match release record", w.feishu != "")
		}
	}
	note := func(s string) { w.db.note(j.ID, s) }
	finish := func(status, msg string) error {
		if e := w.db.finish(j, status, msg, w.feishu != ""); e != nil {
			return e
		}
		if status != "rollback_failed" {
			w.cleanup(p, j.ID)
		}
		return nil
	}
	fail := func(e error) error {
		if errors.Is(e, errStale) {
			return finish("superseded", e.Error())
		}
		return finish("failed", e.Error())
	}
	check := func() error {
		if j.Source == "rollback" {
			return nil
		}
		current, e := w.db.status(p.Name)
		if e != nil {
			return e
		}
		if current.Paused && j.Source != "manual" {
			return errStale
		}
		sha, e := w.engine.head(ctx, p)
		if e != nil {
			return e
		}
		if j.SHA == "" {
			j.SHA = sha
		} else if sha != j.SHA {
			return errStale
		}
		return nil
	}
	if j.Source != "rollback" {
		note("resolve " + p.Branch)
		if e = check(); e != nil {
			return fail(e)
		}
		if j.Source != "manual" && st.Revision == j.SHA {
			return finish("superseded", "already active")
		}
		j.Target = j.ID
		if _, e = w.db.Exec("UPDATE jobs SET sha=?,target=? WHERE id=?", j.SHA, j.Target, j.ID); e != nil {
			return e
		}
		if e = w.engine.build(ctx, p, j, note); e != nil {
			return fail(e)
		}
	} else if j.Target == 0 || j.Target != st.Previous {
		return fail(errors.New("previous release changed"))
	}
	note("start candidate")
	port, e := w.engine.up(ctx, p, j.Target)
	if e != nil {
		w.stop(p, j.Target, j.ID)
		return fail(fmt.Errorf("candidate: %w", e))
	}
	if e = health(ctx, w.cfg.backend(port), p.Health, "", w.cfg.HealthTimeout); e != nil {
		w.stop(p, j.Target, j.ID)
		return fail(fmt.Errorf("candidate: %w", e))
	}
	if e = check(); e != nil {
		w.stop(p, j.Target, j.ID)
		return fail(e)
	}
	if _, e = w.db.Exec("UPDATE jobs SET status='switching' WHERE id=?", j.ID); e != nil {
		w.stop(p, j.Target, j.ID)
		return e
	}
	note("switch and verify " + p.Listen)
	candidate := Route{j.Target, j.SHA, port}
	if e = writeRoute(w.cfg, p.Name, candidate); e != nil {
		w.stop(p, j.Target, j.ID)
		return fail(e)
	}
	if e = health(ctx, p.Listen, p.Health, j.SHA, w.cfg.HealthTimeout); e != nil {
		note("post-switch probe failed; restoring prior route")
		if err := writeRoute(w.cfg, p.Name, prev); err != nil {
			return finish("rollback_failed", "cannot restore route")
		}
		w.stop(p, j.Target, j.ID)
		if prev.Release == 0 {
			return fail(errors.New("first release failed; no previous release"))
		}
		if err := health(context.Background(), p.Listen, p.Health, prev.SHA, w.cfg.HealthTimeout); err != nil {
			return finish("rollback_failed", "previous release not ready; inspect route")
		}
		return finish("rolled_back", "online check failed; previous release restored")
	}
	if e = finish("success", "verified "+j.SHA); e != nil {
		return e
	}
	if e = w.cfg.recordActive(p, j.Target); e != nil {
		note("could not refresh current symlink")
	}
	w.stop(p, st.Current, j.ID)
	return nil
}

// Rebuild volatile routing data from the last committed release. A crash during
// switching conservatively restores that release rather than repeating a build.
func (w *Worker) recover(ctx context.Context, p Project) error {
	st, e := w.db.status(p.Name)
	if e != nil {
		return e
	}
	var current Route
	if st.Current > 0 {
		port, e := w.engine.up(ctx, p, st.Current)
		if e != nil {
			return e
		}
		if e = health(ctx, w.cfg.backend(port), p.Health, "", w.cfg.HealthTimeout); e != nil {
			return e
		}
		current = Route{st.Current, st.Revision, port}
	}
	if e = writeRoute(w.cfg, p.Name, current); e != nil {
		return e
	}
	if st.Current > 0 {
		if e = w.cfg.recordActive(p, st.Current); e != nil {
			log.Printf("%s current symlink: %v", p.Name, e)
		}
	}
	interrupted, e := w.db.jobs("WHERE project=? AND status IN ('running','switching')", p.Name)
	if e != nil {
		return e
	}
	for _, j := range interrupted {
		if j.Target != 0 && j.Target != st.Current {
			w.stop(p, j.Target, j.ID)
		}
		if e = w.db.finish(j, "failed", "interrupted; restored last committed route", w.feishu != ""); e != nil {
			return e
		}
	}
	return nil
}
