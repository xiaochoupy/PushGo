package main

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestCardAndNetwork(t *testing.T) {
	w, f, p := fixture(t)
	p.Repo = "git@github.com:org/site.git"
	p.Network = "shop-internal"
	dir := t.TempDir()
	t.Setenv("PUSHGO_REPORT_DIR", dir)
	t.Setenv("PUSHGO_REPORT_URL", "https://example.com/runs/")
	if push(http.HandlerFunc(w.hooks), f.sha, "refs/heads/master", "demo", secret) != 202 {
		t.Fatal("hook failed")
	}
	_, e := w.db.Exec("UPDATE revisions SET actor='actor1', subject=?", cardText("fix: test <at id=all>hello</at>", 120))
	fatal(t, e)
	j, e := w.db.claim(p.Name)
	fatal(t, e)
	fatal(t, w.run(t.Context(), p, j))
	rows, e := w.db.jobs("WHERE id=?", j.ID)
	fatal(t, e)
	b, e := json.Marshal(w.card(p, rows[0], f.sha))
	fatal(t, e)
	for _, str := range []string{"green", "actor1", "fix: test", "查看工作流", "https://example.com/runs/", "https://github.com/org/site/commit/"} {
		if !strings.Contains(string(b), str) {
			t.Fatal(str)
		}
	}
	files, e := os.ReadDir(dir)
	fatal(t, e)
	if len(files) != 1 || strings.Contains(string(b), "\\u003cat") {
		t.Fatal("report or markup")
	}
	specText := string(spec(p, 1))
	if !strings.Contains(specText, "shop-internal") || !strings.Contains(specText, "external") || strings.Contains(specText, "volumes") {
		t.Fatal(specText)
	}
}

func TestCardTitleShowsResult(t *testing.T) {
	w, _, p := fixture(t)
	t.Setenv("PUSHGO_REPORT_DIR", "")
	p.Name = "back-service"
	for _, c := range []struct{ source, status, color, title string }{
		{"push", "success", "green", "✅ 部署成功"},
		{"manual", "failed", "red", "❌ 部署失败"},
		{"push", "rolled_back", "orange", "⚠️ 部署失败，已回滚"},
		{"push", "rollback_failed", "red", "❌ 回滚失败"},
		{"rollback", "success", "green", "✅ 回滚成功"},
		{"rollback", "failed", "red", "❌ 回滚失败"},
	} {
		header := w.card(p, Job{Source: c.source, Status: c.status}, "")["header"].(map[string]any)
		if header["template"] != c.color || header["title"].(map[string]string)["content"] != c.title+" · back-service" {
			t.Errorf("%+v: %+v", c, header)
		}
	}
}
