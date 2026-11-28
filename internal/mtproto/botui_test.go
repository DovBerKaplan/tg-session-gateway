package mtproto

// The bot-UI surface over HTTP: REST aliases and method names reach the
// same adapters; callback bytes survive base64; query_id keeps its
// precision as a string.

import (
	"strings"
	"testing"
)

func botUIPost(t *testing.T, base, path, body string) (int, map[string]any) {
	t.Helper()
	return mtDo(t, "POST", base, "/v1/sessions/u1"+path, body, itestAPP)
}

func TestBotUICallbackEndpoint(t *testing.T) {
	fake := &fakeMTClient{}
	app, ts := newTestApp(t, fake, t.TempDir())
	regADM(t, ts.URL, "u1")
	waitLive(t, app, fake, "u1")

	// base64 data carries non-UTF-8 bytes exactly ("AP9ucA==" = 00 ff 'n' 'p')
	code, body := botUIPost(t, ts.URL, "/callback", `{"chat_id":424242,"message_id":101,"data":"AP9ucA=="}`)
	if code != 200 || body["ok"] != true {
		t.Fatalf("callback=%d %v", code, body)
	}
	res := body["result"].(map[string]any)
	if res["answered"] != true || res["timeout"] != false || res["cache_time"] != float64(5) {
		t.Fatalf("answer=%v", res)
	}
	if got := fake.callbacks[0]; string(got.Data) != "\x00\xffnp" || got.ChatID != 424242 || got.MessageID != 101 {
		t.Fatalf("press=%+v", got)
	}

	// method-name form and the UTF-8 convenience key
	code, _ = scanProxy(t, ts.URL, "u1", "request_callback_answer", `{"chat_id":424242,"message_id":101,"callback_data":"np:2"}`)
	if code != 200 || string(fake.callbacks[1].Data) != "np:2" {
		t.Fatalf("method form=%d %+v", code, fake.callbacks)
	}

	// game press needs no data
	code, _ = botUIPost(t, ts.URL, "/callback", `{"chat_id":1,"message_id":2,"game":true}`)
	if code != 200 || !fake.callbacks[2].Game {
		t.Fatalf("game=%d", code)
	}

	// bad input is an adapter error, not a Telegram call
	// (distinct chats: each call still spends that chat's rate token)
	for _, bad := range []string{`{"chat_id":11,"message_id":2}`, `{"chat_id":12,"data":"eA=="}`, `{"chat_id":13,"message_id":2,"data":"%%%"}`} {
		if code, _ := botUIPost(t, ts.URL, "/callback", bad); code != 500 {
			t.Fatalf("bad %s=%d", bad, code)
		}
	}
	if len(fake.callbacks) != 3 {
		t.Fatalf("bad input reached the client: %d", len(fake.callbacks))
	}

	// the bot not answering in time is reported, not failed
	fake.mu.Lock()
	fake.callbackTimeout = true
	fake.mu.Unlock()
	code, body = botUIPost(t, ts.URL, "/callback", `{"chat_id":14,"message_id":2,"data":"eA=="}`)
	if res := body["result"].(map[string]any); code != 200 || res["timeout"] != true || res["answered"] != false {
		t.Fatalf("timeout=%d %v", code, body)
	}
}

func TestBotUIInlineEndpoints(t *testing.T) {
	fake := &fakeMTClient{}
	app, ts := newTestApp(t, fake, t.TempDir())
	regADM(t, ts.URL, "u1")
	waitLive(t, app, fake, "u1")

	code, body := botUIPost(t, ts.URL, "/inline/query", `{"bot":"@kotbot","chat_id":424242,"query":"series a","offset":""}`)
	if code != 200 {
		t.Fatalf("inline query=%d %v", code, body)
	}
	res := body["result"].(map[string]any)
	if res["query_id"] != "9007199254740993" || res["next_offset"] != "20" || len(res["results"].([]any)) != 1 {
		t.Fatalf("results=%v", res)
	}
	first := res["results"].([]any)[0].(map[string]any)
	if first["id"] != "r1" || first["send_message"].(map[string]any)["message"] != "Series A" {
		t.Fatalf("first=%v", first)
	}
	if q := fake.inlineQueries[0]; q.Bot != "kotbot" || q.ChatID != 424242 || q.Query != "series a" {
		t.Fatalf("query=%+v", q)
	}
	// numeric bot id
	if code, _ := botUIPost(t, ts.URL, "/inline/query", `{"bot_id":777,"chat_id":1,"query":"x"}`); code != 200 || fake.inlineQueries[1].BotID != 777 {
		t.Fatalf("bot_id=%d %+v", code, fake.inlineQueries)
	}
	if code, _ := botUIPost(t, ts.URL, "/inline/query", `{"chat_id":1,"query":"x"}`); code != 500 {
		t.Fatalf("no bot=%d", code)
	}

	// send: the string query_id round-trips exactly (2^53+1)
	code, body = botUIPost(t, ts.URL, "/inline/send", `{"chat_id":424242,"query_id":"9007199254740993","result_id":"r1"}`)
	if code != 200 || body["result"].(map[string]any)["id"] != float64(7001) {
		t.Fatalf("inline send=%d %v", code, body)
	}
	if s := fake.inlineSends[0]; s.QueryID != 9007199254740993 || s.ResultID != "r1" || s.ChatID != 424242 {
		t.Fatalf("send=%+v", s)
	}
	// a number past float64 precision is refused, not silently rounded
	code, body = botUIPost(t, ts.URL, "/inline/send", `{"chat_id":1,"query_id":9007199254740993,"result_id":"r1"}`)
	if code != 500 || !strings.Contains(body["description"].(string), "precision") {
		t.Fatalf("lossy query_id=%d %v", code, body)
	}
	if code, _ := botUIPost(t, ts.URL, "/inline/send", `{"chat_id":1,"query_id":"5"}`); code != 500 {
		t.Fatalf("no result_id=%d", code)
	}
}

func TestBotUIClassification(t *testing.T) {
	if !methodInReadonlyGroup("get_inline_bot_results") {
		t.Fatal("inline query is a read")
	}
	for _, m := range []string{"request_callback_answer", "send_inline_bot_result"} {
		if methodInReadonlyGroup(m) {
			t.Fatalf("%s acts on the bot: not readonly", m)
		}
		if MethodLane(m, "") != LaneInteractive {
			t.Fatalf("%s must ride the interactive lane", m)
		}
		if isReadMethod(m) {
			t.Fatalf("%s must respect the E4 send pause", m)
		}
	}
	if !isReadMethod("get_inline_bot_results") {
		t.Fatal("inline query stays allowed under the send pause")
	}
}

func TestBotUIAllowlistEnforcedOnRESTAlias(t *testing.T) {
	fake := &fakeMTClient{}
	app, ts := newTestApp(t, fake, t.TempDir())
	regADM(t, ts.URL, "u1")
	waitLive(t, app, fake, "u1")
	_, bearer := registerTestClient(t, ts.URL, "ro", `["readonly"]`, `["u1"]`)
	code, _ := mtDo(t, "POST", ts.URL, "/v1/sessions/u1/callback", `{"chat_id":1,"message_id":2,"game":true}`, bearer)
	if code != 403 || len(fake.callbacks) != 0 {
		t.Fatalf("readonly client pressed a button: %d", code)
	}
	code, _ = mtDo(t, "POST", ts.URL, "/v1/sessions/u1/inline/query", `{"bot":"kotbot","chat_id":1,"query":"x"}`, bearer)
	if code != 200 {
		t.Fatalf("readonly client inline query=%d", code)
	}
}
