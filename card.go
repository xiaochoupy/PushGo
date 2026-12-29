package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"html"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type commitInfo struct{ Actor, Subject string }

// Escape markup and Feishu mentions supplied by a commit author.
func cardText(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) > limit {
		s = string([]rune(s)[:limit]) + "…"
	}
	return strings.NewReplacer("<", "＜", ">", "＞", "[", "［", "]", "］", "*", "＊", "_", "＿", "\u0060", "｀", "\\", "＼").Replace(s)
}

func (w *Worker) report(j Job, live, repo string) string {
	dir, base := os.Getenv("PUSHGO_REPORT_DIR"), os.Getenv("PUSHGO_REPORT_URL")
	u, e := url.Parse(base)
	if !filepath.IsAbs(dir) || e != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return repo + "/actions"
	}
	mac := hmac.New(sha256.New, []byte(w.secret))
	fmt.Fprintf(mac, "pushgo/report/%s/%d/%s/%d", j.Project, j.ID, j.SHA, j.Started)
	file := fmt.Sprintf("%x.html", mac.Sum(nil))
	stages, e := w.db.logs(j.ID)
	if e != nil {
		log.Printf("read report for job %d failed", j.ID)
		return repo + "/actions"
	}
	page := fmt.Sprintf(`<!doctype html><html lang="zh-CN"><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex,nofollow"><title>PushGo · #%d</title>
<style>body{font:16px/1.7 system-ui;background:#f5f7f8;color:#153530;margin:6vh auto;max-width:850px;padding:1em}pre{background:#132826;color:#e5fff5;padding:1.4em;border-radius:14px;overflow-wrap:anywhere;white-space:pre-wrap}a{color:#12634e}</style>
<main><b>PushGo / #%d</b><h1>%s · %s</h1><p>目标提交 %s　在线提交 %s　耗时 %d 秒</p>
<pre>%s</pre><a rel="noreferrer" href="%s">查看仓库 ↗</a></main></html>`,
		j.ID, j.ID, html.EscapeString(j.Project), html.EscapeString(j.Status), shortSHA(j.SHA), shortSHA(live), j.Finished-j.Started, html.EscapeString(stages), html.EscapeString(repo))
	if e = atomicFile(filepath.Join(dir, file), []byte(page), 0644); e != nil {
		log.Printf("write report for job %d failed: %v", j.ID, e)
		return repo + "/actions"
	}
	return strings.TrimRight(base, "/") + "/" + file
}

func (w *Worker) card(p Project, j Job, live string) map[string]any {
	repo := strings.TrimSuffix(strings.Replace(p.Repo, "git@github.com:", "https://github.com/", 1), ".git")
	var info commitInfo
	if e := w.db.QueryRow("SELECT actor,subject FROM revisions WHERE project=? AND sha=?", p.Name, j.SHA).Scan(&info.Actor, &info.Subject); e != nil {
		info = commitInfo{}
	}
	if info.Actor == "" {
		info.Actor = "—"
	}
	if info.Subject == "" {
		info.Subject = "—"
	}
	color, status := "red", "❌ 部署失败"
	switch {
	case j.Status == "rolled_back":
		color, status = "orange", "⚠️ 部署失败，已回滚"
	case j.Status == "rollback_failed" || (j.Source == "rollback" && j.Status == "failed"):
		status = "❌ 回滚失败"
	case j.Source == "rollback" && j.Status == "success":
		color, status = "green", "✅ 回滚成功"
	case j.Status == "success":
		color, status = "green", "✅ 部署成功"
	}
	gh := "未检查"
	if strings.Contains(j.Detail, "git ") {
		gh = "⚠️ Git 操作失败"
	} else if j.Source == "push" || j.Source != "rollback" && j.SHA != "" {
		gh = "✅ GitHub 连接正常"
	}
	commit := "—"
	if revision.MatchString(j.SHA) {
		commit = fmt.Sprintf("[%s](%s/commit/%s)", shortSHA(j.SHA), repo, j.SHA)
	}
	text := fmt.Sprintf("**项目**: %s\n**状态**: %s\n**分支**: %s\n**提交**: %s\n**提交者**: %s\n**提交信息**: %s\n**GitHub 状态**: %s",
		p.Name, status, cardText(p.Branch, 90), commit, info.Actor, info.Subject, gh)
	if j.Status != "success" || j.Source == "rollback" {
		text += fmt.Sprintf("\n**线上版本**: %s\n**详情**: %s", shortSHA(live), cardText(j.Detail, 180))
	}
	plain := func(s string) map[string]string { return map[string]string{"tag": "plain_text", "content": s} }
	button := func(label, link string) map[string]any {
		return map[string]any{"tag": "button", "type": "default", "text": plain(label), "url": link}
	}
	stamp := time.Unix(j.Finished, 0).In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04:05")
	return map[string]any{
		"header": map[string]any{"template": color, "title": plain(status + " · " + p.Name)},
		"elements": []any{
			map[string]any{"tag": "div", "text": map[string]string{"tag": "lark_md", "content": text}},
			map[string]string{"tag": "hr"},
			map[string]any{"tag": "action", "actions": []any{button("📋 查看工作流", w.report(j, live, repo)), button("📦 查看仓库", repo)}},
			map[string]string{"tag": "hr"},
			map[string]any{"tag": "note", "elements": []any{plain(fmt.Sprintf("部署时间: %s · #%d · %d 秒", stamp, j.ID, j.Finished-j.Started))}},
		},
	}
}
