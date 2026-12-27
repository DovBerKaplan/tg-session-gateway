package botapi

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSynthetic429Shape(t *testing.T) {
	r := synthetic429(7, "")
	if r.status != 429 {
		t.Fatalf("status=%d", r.status)
	}
	body, _ := r.jsonBody.(map[string]any)
	if body["ok"] != false || body["error_code"] != 429 {
		t.Fatalf("body=%v", body)
	}
	params, _ := body["parameters"].(map[string]any)
	if params["retry_after"] != 7 {
		t.Fatalf("retry_after=%v", params["retry_after"])
	}
	if r.header["Retry-After"] != "7" {
		t.Fatalf("Retry-After header=%v", r.header)
	}
	desc, _ := body["description"].(string)
	if !strings.Contains(desc, "retry after 7") {
		t.Fatalf("description=%q", desc)
	}
}

func TestRewriteGetFileAbsolutePath(t *testing.T) {
	p := &Proxy{pathPrefix: "/tgapi", localKind: true}
	in := []byte(`{"ok":true,"result":{"file_id":"X","file_path":"/var/lib/telegram-bot-api/files/doc.bin"}}`)
	out := p.rewriteGetFileBody("123:tok", in)
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	fp := parsed["result"].(map[string]any)["file_path"].(string)
	want := "tgapi/file/bot123:tok/var/lib/telegram-bot-api/files/doc.bin"
	if fp != want {
		t.Fatalf("file_path=%q want %q", fp, want)
	}
}

func TestRewriteGetFileRelativeUnchanged(t *testing.T) {
	p := &Proxy{pathPrefix: "/tgapi", localKind: true}
	in := []byte(`{"ok":true,"result":{"file_path":"documents/file_1"}}`)
	out := p.rewriteGetFileBody("123:tok", in)
	if string(out) != string(in) {
		t.Fatalf("relative path should stay unchanged: %s", out)
	}
}

func TestGetWebhookInfoGatewayOwned(t *testing.T) {
	fake := newFakeTelegram(nil)
	_, ts := newTestApp(t, fake, t.TempDir())
	base := ts.URL
	code, body := post(t, base, "/admin/bots", `{"token":"710000:wh","alias":"wh"}`,
		map[string]string{"Authorization": "Bearer adm-secret"})
	if code != 200 {
		t.Fatalf("register=%d %v", code, body)
	}
	code, body = post(t, base, "/tgapi/bot710000:wh/getWebhookInfo", `{}`, nil)
	if code != 200 || body["ok"] != true {
		t.Fatalf("getWebhookInfo=%d %v", code, body)
	}
	res, _ := body["result"].(map[string]any)
	if res["url"] != "" {
		t.Fatalf("expected empty webhook url, got %v", res)
	}
	code, body = post(t, base, "/tgapi/bot710000:wh/setWebhook", `{"url":"https://x"}`, nil)
	if code != 403 {
		t.Fatalf("setWebhook=%d want 403 (%v)", code, body)
	}
}

func TestBareBotPathAndTestDC(t *testing.T) {
	fake := newFakeTelegram(nil)
	cfg := testCfg(t.TempDir())
	cfg.PathPrefix = "none"
	app, err := NewApp(cfg, fake)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(appMux(app))
	t.Cleanup(func() { ts.Close(); app.Close() })

	code, body := post(t, ts.URL, "/admin/bots", `{"token":"720000:bare","alias":"bare"}`,
		map[string]string{"Authorization": "Bearer adm-secret"})
	if code != 200 {
		t.Fatalf("register=%d %v", code, body)
	}
	code, body = post(t, ts.URL, "/bot720000:bare/getMe", `{}`, nil)
	if code != 200 || body["ok"] != true {
		t.Fatalf("bare getMe=%d %v", code, body)
	}
	code, body = post(t, ts.URL, "/bot720000:bare/test/getMe", `{}`, nil)
	if code != 200 || body["ok"] != true {
		t.Fatalf("test DC getMe=%d %v", code, body)
	}
}

func TestExtractMultipartChatUsername(t *testing.T) {
	prefix := []byte("--B\r\nContent-Disposition: form-data; name=\"chat_id\"\r\n\r\n@mychannel\r\n")
	id, user := extractMultipartChat(prefix)
	if id != nil || user != "@mychannel" {
		t.Fatalf("id=%v user=%q", id, user)
	}
	prefix2 := []byte("--B\r\nContent-Disposition: form-data; name=\"chat_id\"\r\n\r\n-100123\r\n")
	id, user = extractMultipartChat(prefix2)
	if user != "" || id == nil || *id != -100123 {
		t.Fatalf("id=%v user=%q", id, user)
	}
}

func TestRedactToken(t *testing.T) {
	got := RedactToken("123456:AAHEsecretTOKEN99")
	if strings.Contains(got, "secret") || !strings.Contains(got, "***") {
		t.Fatalf("redact=%q", got)
	}
}

func TestLearnFloodFromDescription(t *testing.T) {
	fake := newFakeTelegram(nil)
	app, _ := newTestApp(t, fake, t.TempDir())
	s, err := app.Mgr.Attach(t.Context(), "fl", "730000:fl", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	resp := &httpResponse{
		StatusCode: 400,
		Body:       []byte(`{"ok":false,"error_code":400,"description":"FloodWait(12)"}`),
	}
	app.Proxy.learnFlood(s, nil, "sendMessage", resp)
	if s.real429Total() < 1 {
		t.Fatal("expected real 429 learning from FloodWait description")
	}
}

func TestFileRouteServesLocalDiskPath(t *testing.T) {
	fake := newFakeTelegram(nil)
	cfg := testCfg(t.TempDir())
	cfg.UpstreamKind = "local"
	shared := t.TempDir()
	cfg.LocalFilesDir = shared
	app, err := NewApp(cfg, fake)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(appMux(app))
	t.Cleanup(func() { ts.Close(); app.Close() })
	auth := map[string]string{"Authorization": "Bearer adm-secret"}

	code, body := post(t, ts.URL, "/admin/bots", `{"token":"740000:disk","alias":"disk"}`, auth)
	if code != 200 {
		t.Fatalf("register=%d %v", code, body)
	}

	write := func(p, data string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// absolute path in the bot's own directory: served straight from disk
	tmp := write(filepath.Join(shared, "740000:disk", "documents", "doc.bin"), "DISKBYTES")
	code, raw := get(t, ts.URL, "/tgapi/file/bot740000:disk"+tmp, nil)
	if code != 200 || raw != "DISKBYTES" {
		t.Fatalf("disk file=%d %q", code, raw)
	}

	// the server's own files and other bots' files never come from disk
	for _, p := range []string{
		write(filepath.Join(shared, "webhooks_db.binlog"), "PRIVATE"),
		write(filepath.Join(shared, "750000:other", "documents", "doc.bin"), "PRIVATE"),
	} {
		if _, raw := get(t, ts.URL, "/tgapi/file/bot740000:disk"+p, nil); strings.Contains(raw, "PRIVATE") {
			t.Fatalf("%s was served to another bot", p)
		}
	}

	// volume-shaped path without the leading slash: recognized as absolute,
	// stat fails on this host, falls through to the upstream fetch
	code, _ = get(t, ts.URL, "/tgapi/file/bot740000:disk/var/lib/telegram-bot-api/files/none.bin", nil)
	if code != 200 {
		t.Fatalf("abs-shaped fallthrough=%d want upstream status", code)
	}
}

func TestOpenLocalFile(t *testing.T) {
	const token = "1:own"
	base := t.TempDir()
	shared := filepath.Join(base, "shared")
	mk := func(parts ...string) string {
		t.Helper()
		p := filepath.Join(parts...)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	outside := mk(base, "other.bin")
	doc := mk(shared, token, "documents", "a.bin")
	testDC := mk(shared, token+":T", "documents", "a.bin")
	tilde := mk(shared, "1~own", "documents", "a.bin")
	foreign := mk(shared, "2:other", "documents", "a.bin")
	longer := mk(shared, token+"er", "documents", "a.bin")
	server := mk(shared, "webhooks_db.binlog")
	links := map[string]string{
		filepath.Join(shared, token, "out.bin"):     outside,
		filepath.Join(shared, token, "foreign.bin"): filepath.Join("..", "2:other", "documents", "a.bin"),
		filepath.Join(shared, "3:link"):             "2:other",
	}
	for link, target := range links {
		if err := os.Symlink(target, link); err != nil {
			t.Skip("symlinks unavailable")
		}
	}
	for _, c := range []struct {
		name, dir, token, path string
		want                   bool
	}{
		{"own file", shared, token, doc, true},
		{"leading slash lost in the URL", shared, token, strings.TrimPrefix(doc, "/"), true},
		{"own file on the test DC", shared, token, testDC, true},
		{"own file, no colon in names", shared, token, tilde, true},
		{"another bot's file", shared, token, foreign, false},
		{"token that starts with ours", shared, token, longer, false},
		{"another bot's file through dots", shared, token, filepath.Join(shared, token) + "/../2:other/documents/a.bin", false},
		{"another bot's file through a symlink", shared, token, filepath.Join(shared, token, "foreign.bin"), false},
		{"own directory is a symlink", shared, "3:link", filepath.Join(shared, "3:link", "documents", "a.bin"), false},
		{"the server's own file", shared, token, server, false},
		{"outside the volume", shared, token, outside, false},
		{"outside through dots", shared, token, shared + "/../other.bin", false},
		{"outside through a symlink", shared, token, filepath.Join(shared, token, "out.bin"), false},
		{"token made of dots", shared, "..", shared + "/../other.bin", false},
		{"directory", shared, token, filepath.Join(shared, token, "documents"), false},
		{"own directory itself", shared, token, filepath.Join(shared, token), false},
		{"relative upstream path", shared, token, "documents/a.bin", false},
		{"no token", shared, "", doc, false},
		{"disabled", "", token, doc, false},
	} {
		f, _, ok := openLocalFile(c.dir, c.token, c.path)
		if ok {
			_ = f.Close()
		}
		if ok != c.want {
			t.Errorf("%s: served=%v want %v", c.name, ok, c.want)
		}
	}
}
