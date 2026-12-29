package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

func checkFeishu(s string) error {
	if s == "" {
		return nil
	}
	u, e := url.Parse(s)
	if e != nil || u.Scheme != "https" || (u.Host != "open.feishu.cn" && u.Host != "open.larksuite.com") || u.User != nil || !strings.HasPrefix(u.Path, "/open-apis/bot/v2/hook/") {
		return errors.New("invalid PUSHGO_FEISHU_URL")
	}
	return nil
}

func shortSHA(s string) string {
	if len(s) >= 8 {
		return s[:8]
	}
	if s == "" {
		return "-"
	}
	return s
}
func postFeishu(ctx context.Context, endpoint, key, msg string) error {
	body := map[string]any{"msg_type": "text", "content": map[string]string{"text": msg}}
	if key != "" {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		mac := hmac.New(sha256.New, []byte(ts+"\n"+key))
		body["timestamp"] = ts
		body["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	b, _ := json.Marshal(body)
	req, e := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(b))
	if e != nil {
		return errors.New("invalid notifier URL")
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, e := client.Do(req)
	if e != nil {
		return errors.New("notification transport failure")
	}
	defer res.Body.Close()
	var ack struct {
		Code       *int `json:"code"`
		StatusCode *int `json:"StatusCode"`
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 16384)).Decode(&ack) != nil {
		return errors.New("bad notification response")
	}
	if (ack.Code != nil && *ack.Code == 0) || (ack.Code == nil && ack.StatusCode != nil && *ack.StatusCode == 0) {
		return nil
	}
	return errors.New("notification rejected")
}

func (w *Worker) sendDue(ctx context.Context) error {
	jobs, e := w.db.jobs("WHERE notify_at BETWEEN 1 AND ? ORDER BY notify_at LIMIT 1", time.Now().Unix())
	if e != nil || len(jobs) == 0 {
		return e
	}
	j := jobs[0]
	var attempts int
	var live string
	if e = w.db.QueryRow("SELECT attempts,live FROM jobs WHERE id=?", j.ID).Scan(&attempts, &live); e != nil {
		return e
	}
	p, _ := w.cfg.project(j.Project)
	if j.Status == "rollback_failed" {
		live = "unknown"
	}
	msg := fmt.Sprintf("PushGo #%d  %s / %s\n%s · %s\n目标 %s  在线 %s  用时 %d 秒\n%.220s", j.ID, j.Project, p.Branch, j.Source, j.Status, shortSHA(j.SHA), shortSHA(live), j.Finished-j.Started, j.Detail)
	e = postFeishu(ctx, w.feishu, os.Getenv("PUSHGO_FEISHU_SECRET"), msg)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var next int64
	if e != nil {
		delays := []int64{10, 60, 300}
		if attempts < len(delays) {
			next = time.Now().Unix() + delays[attempts]
		}
		w.db.note(j.ID, fmt.Sprintf("Feishu delivery failed (attempt %d)", attempts+1))
	} else {
		w.db.note(j.ID, "Feishu notification delivered")
	}
	_, e = w.db.Exec("UPDATE jobs SET notify_at=?,attempts=attempts+1 WHERE id=?", next, j.ID)
	return e
}

func (w *Worker) notify(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if e := w.sendDue(ctx); e != nil {
				log.Printf("notifier: %v", e)
			}
		}
	}
}
