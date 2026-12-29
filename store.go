package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Job struct {
	ID                                   int64
	Project, Source, SHA, Status, Detail string
	Target, Started, Finished            int64
}

type Status struct {
	Project           string
	Current, Previous int64
	Revision          string
	Paused            bool
	Last              *Job
	Pending           int
}

type Store struct{ *sql.DB }

const jobFields = "id,project,source,sha,status,detail,target,started,finished"
const schema = `
CREATE TABLE IF NOT EXISTS projects(
 name TEXT PRIMARY KEY,current INTEGER NOT NULL DEFAULT 0,previous INTEGER NOT NULL DEFAULT 0,
 paused INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS jobs(
 id INTEGER PRIMARY KEY AUTOINCREMENT,project TEXT NOT NULL,source TEXT NOT NULL,
 sha TEXT NOT NULL,status TEXT NOT NULL DEFAULT 'queued',detail TEXT NOT NULL DEFAULT '',
 target INTEGER NOT NULL DEFAULT 0,started INTEGER NOT NULL DEFAULT 0,finished INTEGER NOT NULL DEFAULT 0,
 live TEXT NOT NULL DEFAULT '',notify_at INTEGER NOT NULL DEFAULT 0,attempts INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS queue ON jobs(project,status,id);
CREATE INDEX IF NOT EXISTS by_revision ON jobs(project,sha);
CREATE TABLE IF NOT EXISTS revisions(project TEXT,sha TEXT,actor TEXT,subject TEXT,PRIMARY KEY(project,sha));
CREATE TABLE IF NOT EXISTS deliveries(project TEXT,delivery TEXT,job INTEGER NOT NULL,PRIMARY KEY(project,delivery));
CREATE TABLE IF NOT EXISTS events(job INTEGER,ts INTEGER,message TEXT);
CREATE INDEX IF NOT EXISTS events_job ON events(job);
`

func openStore(c Config) (Store, error) {
	db, e := sql.Open("sqlite", filepath.Join(c.State, "pushgo.db"))
	if e != nil {
		return Store{}, e
	}
	db.SetMaxOpenConns(1)
	if _, e = db.Exec("PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA busy_timeout=5000;" + schema); e != nil {
		db.Close()
		return Store{}, e
	}
	for _, p := range c.Projects {
		if _, e = db.Exec("INSERT OR IGNORE INTO projects(name) VALUES(?)", p.Name); e != nil {
			db.Close()
			return Store{}, e
		}
	}
	return Store{db}, nil
}

type scanner interface{ Scan(...any) error }

func getJob(r scanner) (j Job, e error) {
	e = r.Scan(&j.ID, &j.Project, &j.Source, &j.SHA, &j.Status, &j.Detail, &j.Target, &j.Started, &j.Finished)
	return
}

func (s Store) jobs(where string, args ...any) (out []Job, err error) {
	rows, e := s.Query("SELECT "+jobFields+" FROM jobs "+where, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		j, e := getJob(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s Store) status(name string) (st Status, err error) {
	st.Project = name
	err = s.QueryRow(`SELECT current,previous,paused,coalesce((SELECT sha FROM jobs WHERE id=current),''),
 (SELECT count(*) FROM jobs WHERE project=name AND status='queued') FROM projects WHERE name=?`, name).Scan(&st.Current, &st.Previous, &st.Paused, &st.Revision, &st.Pending)
	if err != nil {
		return
	}
	j, e := getJob(s.QueryRow("SELECT "+jobFields+" FROM jobs WHERE project=? ORDER BY id DESC LIMIT 1", name))
	if e == nil {
		st.Last = &j
	} else if !errors.Is(e, sql.ErrNoRows) {
		err = e
	}
	return
}

// All matching projects and their delivery receipts are accepted atomically.
func (s Store) enqueue(ctx context.Context, names []string, source, sha, delivery string, meta ...commitInfo) ([]int64, error) {
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var ids []int64
	for _, name := range names {
		var id, prev int64
		var paused bool
		if err = tx.QueryRow("SELECT paused,previous FROM projects WHERE name=?", name).Scan(&paused, &prev); err != nil {
			return nil, err
		}
		if len(meta) > 0 {
			if _, err = tx.Exec("INSERT OR IGNORE INTO revisions(project,sha,actor,subject) VALUES(?,?,?,?)", name, sha, meta[0].Actor, meta[0].Subject); err != nil {
				return nil, err
			}
		}
		if delivery != "" {
			e := tx.QueryRow("SELECT job FROM deliveries WHERE project=? AND delivery=?", name, delivery).Scan(&id)
			if e == nil {
				ids = append(ids, id)
				continue
			}
			if e != sql.ErrNoRows {
				return nil, e
			}
		}
		auto := source == "push" || source == "sync"
		if auto && paused {
			continue
		}
		var target int64
		if source == "manual" {
			var pending int
			if err = tx.QueryRow("SELECT count(*) FROM jobs WHERE project=? AND source='rollback' AND status IN ('queued','running','switching')", name).Scan(&pending); err != nil {
				return nil, err
			}
			if pending != 0 {
				return nil, errors.New("rollback in progress")
			}
		}
		if source == "rollback" {
			if prev == 0 {
				return nil, errors.New("no previous healthy release")
			}
			var active int
			if err = tx.QueryRow("SELECT count(*) FROM jobs WHERE project=? AND (status IN ('running','switching') OR (status='queued' AND source IN ('manual','rollback')))", name).Scan(&active); err != nil {
				return nil, err
			}
			if active != 0 {
				return nil, errors.New("wait for active job before rolling back")
			}
			if _, err = tx.Exec("UPDATE projects SET paused=1 WHERE name=?", name); err != nil {
				return nil, err
			}
			target = prev
			if err = tx.QueryRow("SELECT sha FROM jobs WHERE id=?", prev).Scan(&sha); err != nil {
				return nil, err
			}
		}
		if auto {
			// Keep the last failed SHA from retrying forever. Superseded jobs are not failures.
			e := tx.QueryRow(`SELECT id FROM jobs WHERE project=? AND sha=? AND
   (status IN ('queued','running','switching') OR
   id=(SELECT current FROM projects WHERE name=?) OR
   (status IN ('failed','rolled_back','rollback_failed') AND id=(SELECT max(id) FROM jobs WHERE project=? AND status!='superseded')))
   ORDER BY id DESC LIMIT 1`, name, sha, name, name).Scan(&id)
			if e != nil && e != sql.ErrNoRows {
				return nil, e
			}
		}
		if id == 0 {
			res, e := tx.Exec("INSERT INTO jobs(project,source,sha,target) VALUES(?,?,?,?)", name, source, sha, target)
			if e != nil {
				return nil, e
			}
			id, e = res.LastInsertId()
			if e != nil {
				return nil, e
			}
		}
		if delivery != "" {
			if _, err = tx.Exec("INSERT INTO deliveries(project,delivery,job) VALUES(?,?,?)", name, delivery, id); err != nil {
				return nil, err
			}
		}
		ids = append(ids, id)
	}
	return ids, tx.Commit()
}

func (s Store) claim(name string) (Job, error) {
	return getJob(s.QueryRow(`UPDATE jobs SET status='running',started=? WHERE id=(
 SELECT id FROM jobs WHERE project=? AND status='queued' AND (source IN ('manual','rollback') OR (SELECT paused FROM projects WHERE name=?)=0)
 ORDER BY CASE WHEN source IN ('manual','rollback') THEN 0 ELSE 1 END,id DESC LIMIT 1) RETURNING `+jobFields, time.Now().Unix(), name, name))
}

func (s Store) note(id int64, msg string) {
	_, _ = s.Exec("INSERT INTO events(job,ts,message) VALUES(?,?,?)", id, time.Now().Unix(), msg)
}

func (s Store) logs(id int64) (string, error) {
	var status string
	if e := s.QueryRow("SELECT status FROM jobs WHERE id=?", id).Scan(&status); e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			return "", errors.New("job not found")
		}
		return "", e
	}
	rows, e := s.Query("SELECT ts,message FROM events WHERE job=? ORDER BY rowid", id)
	if e != nil {
		return "", e
	}
	defer rows.Close()
	var buf strings.Builder
	for rows.Next() {
		var ts int64
		var msg string
		if e = rows.Scan(&ts, &msg); e != nil {
			return "", e
		}
		fmt.Fprintf(&buf, "%s  %s\n", time.Unix(ts, 0).Format(time.RFC3339), msg)
	}
	if buf.Len() == 0 {
		return status, rows.Err()
	}
	return buf.String(), rows.Err()
}

func (s Store) finish(j Job, status, detail string, notify bool) error {
	tx, e := s.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	if status == "success" {
		if _, e = tx.Exec("UPDATE projects SET previous=current,current=? WHERE name=?", j.Target, j.Project); e != nil {
			return e
		}
	}
	if status == "rollback_failed" {
		if _, e = tx.Exec("UPDATE projects SET paused=1 WHERE name=?", j.Project); e != nil {
			return e
		}
	}
	var when int64
	if notify && status != "superseded" {
		when = now
	}
	_, e = tx.Exec(`UPDATE jobs SET sha=?,target=?,status=?,detail=?,finished=?,notify_at=?,
 live=coalesce((SELECT sha FROM jobs WHERE id=(SELECT current FROM projects WHERE name=?)),'')
 WHERE id=?`, j.SHA, j.Target, status, detail, now, when, j.Project, j.ID)
	if e != nil {
		return e
	}
	if _, e = tx.Exec("INSERT INTO events(job,ts,message) VALUES(?,?,?)", j.ID, now, status+" "+detail); e != nil {
		return e
	}
	return tx.Commit()
}
