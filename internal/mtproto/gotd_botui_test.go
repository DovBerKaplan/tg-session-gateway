package mtproto

// The gotd bot-UI layer through a fake botUIAPI: request assembly,
// BOT_RESPONSE_TIMEOUT mapping, inline result serialization.

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type fakeBotUIAPI struct {
	cbReqs     []*tg.MessagesGetBotCallbackAnswerRequest
	cbAnswer   *tg.MessagesBotCallbackAnswer
	cbErr      error
	inlineReqs []*tg.MessagesGetInlineBotResultsRequest
	results    *tg.MessagesBotResults
	sendReqs   []*tg.MessagesSendInlineBotResultRequest
	resolved   []string
	botUser    *tg.User
}

func (f *fakeBotUIAPI) MessagesGetBotCallbackAnswer(_ context.Context, req *tg.MessagesGetBotCallbackAnswerRequest) (*tg.MessagesBotCallbackAnswer, error) {
	f.cbReqs = append(f.cbReqs, req)
	if f.cbErr != nil {
		return nil, f.cbErr
	}
	return f.cbAnswer, nil
}

func (f *fakeBotUIAPI) MessagesGetInlineBotResults(_ context.Context, req *tg.MessagesGetInlineBotResultsRequest) (*tg.MessagesBotResults, error) {
	f.inlineReqs = append(f.inlineReqs, req)
	return f.results, nil
}

func (f *fakeBotUIAPI) MessagesSendInlineBotResult(_ context.Context, req *tg.MessagesSendInlineBotResultRequest) (tg.UpdatesClass, error) {
	f.sendReqs = append(f.sendReqs, req)
	return &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateNewMessage{Message: &tg.Message{ID: 55, Message: "via bot"}},
	}}, nil
}

func (f *fakeBotUIAPI) ContactsResolveUsername(_ context.Context, req *tg.ContactsResolveUsernameRequest) (*tg.ContactsResolvedPeer, error) {
	f.resolved = append(f.resolved, req.Username)
	if f.botUser == nil {
		return &tg.ContactsResolvedPeer{}, nil
	}
	return &tg.ContactsResolvedPeer{Users: []tg.UserClass{f.botUser}}, nil
}

func newBotUIClient(fake *fakeBotUIAPI) *gotdClient {
	return &gotdClient{alias: "probe", kind: "user", botUIFake: fake}
}

func TestBotUICallbackRequestAndAnswer(t *testing.T) {
	fake := &fakeBotUIAPI{cbAnswer: &tg.MessagesBotCallbackAnswer{
		Alert: true, HasURL: true, URL: "https://t.me/x", Message: "Loading…", CacheTime: 7,
	}}
	g := newBotUIClient(fake)
	data := []byte{0x00, 0xff, 'n', 'p'}
	ans, err := g.RequestCallbackAnswer(context.Background(), CallbackParams{ChatID: 424242, MessageID: 101, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	if !ans.Answered || ans.Timeout || ans.Message != "Loading…" || !ans.Alert || !ans.HasURL ||
		ans.URL != "https://t.me/x" || ans.CacheTime != 7 {
		t.Fatalf("answer: %+v", ans)
	}
	req := fake.cbReqs[0]
	got, ok := req.GetData()
	if !ok || string(got) != string(data) || req.MsgID != 101 || req.Game {
		t.Fatalf("request: %+v", req)
	}
	if p, ok := req.Peer.(*tg.InputPeerUser); !ok || p.UserID != 424242 {
		t.Fatalf("peer: %#v", req.Peer)
	}

	// game press: no data flag
	if _, err := g.RequestCallbackAnswer(context.Background(), CallbackParams{ChatID: 1, MessageID: 2, Game: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.cbReqs[1].GetData(); ok || !fake.cbReqs[1].Game {
		t.Fatalf("game request: %+v", fake.cbReqs[1])
	}
}

func TestBotUICallbackTimeoutIsNotAnError(t *testing.T) {
	fake := &fakeBotUIAPI{cbErr: tgerr.New(400, "BOT_RESPONSE_TIMEOUT")}
	g := newBotUIClient(fake)
	ans, err := g.RequestCallbackAnswer(context.Background(), CallbackParams{ChatID: 1, MessageID: 2, Data: []byte("x")})
	if err != nil || ans.Answered || !ans.Timeout {
		t.Fatalf("timeout: %+v %v", ans, err)
	}

	fake.cbErr = tgerr.New(400, "DATA_INVALID")
	if _, err := g.RequestCallbackAnswer(context.Background(), CallbackParams{ChatID: 1, MessageID: 2, Data: []byte("x")}); !tgerr.Is(err, "DATA_INVALID") {
		t.Fatalf("other errors must surface: %v", err)
	}
}

func TestBotUIRefusedOnBotSession(t *testing.T) {
	fake := &fakeBotUIAPI{}
	g := newBotUIClient(fake)
	g.kind = "bot"
	if _, err := g.RequestCallbackAnswer(context.Background(), CallbackParams{ChatID: 1, MessageID: 2, Game: true}); !errors.Is(err, errBotUIOnBot) {
		t.Fatalf("callback on bot: %v", err)
	}
	if _, err := g.GetInlineBotResults(context.Background(), InlineQueryParams{Bot: "x", ChatID: 1}); !errors.Is(err, errBotUIOnBot) {
		t.Fatalf("inline on bot: %v", err)
	}
	if _, err := g.SendInlineBotResult(context.Background(), InlineSendParams{ChatID: 1, QueryID: 1, ResultID: "a"}); !errors.Is(err, errBotUIOnBot) {
		t.Fatalf("inline send on bot: %v", err)
	}
	if len(fake.cbReqs)+len(fake.inlineReqs)+len(fake.sendReqs) != 0 {
		t.Fatal("no RPC may be spent on a bot session")
	}
}

func TestBotUIInlineQuerySerialization(t *testing.T) {
	kb := &tg.ReplyInlineMarkup{Rows: []tg.KeyboardInlineButtonRow{{Buttons: []tg.KeyboardInlineButton{
		{Text: "More", Type: &tg.InlineButtonTypeCallback{Data: []byte{0x01, 0xfe}}},
	}}}}
	art := &tg.BotInlineResult{ID: "a1", Type: "article", Title: "Series A", Description: "2020",
		Thumb: &tg.WebDocument{URL: "https://x/t.jpg"},
		SendMessage: &tg.BotInlineMessageText{Message: "Series A", ReplyMarkup: kb,
			Entities: []tg.MessageEntityClass{&tg.MessageEntityBold{Offset: 0, Length: 6}}}}
	vid := &tg.BotInlineMediaResult{ID: "v1", Type: "video", Title: "Trailer",
		Document:    &tg.Document{ID: 9, MimeType: "video/mp4", Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{}}},
		SendMessage: &tg.BotInlineMessageMediaAuto{Message: "caption"}}
	fake := &fakeBotUIAPI{
		botUser: &tg.User{ID: 777, AccessHash: 4242, Username: "kotbot", Bot: true},
		results: &tg.MessagesBotResults{QueryID: 9007199254740993, NextOffset: "20", CacheTime: 300,
			Results: []tg.BotInlineResultClass{art, vid}},
	}
	fake.results.SetSwitchPm(tg.InlineBotSwitchPM{Text: "Open bot", StartParam: "inline"})
	g := newBotUIClient(fake)
	res, err := g.GetInlineBotResults(context.Background(), InlineQueryParams{Bot: "kotbot", ChatID: 777, Query: "series a", Offset: "0"})
	if err != nil {
		t.Fatal(err)
	}
	req := fake.inlineReqs[0]
	if u, ok := req.Bot.(*tg.InputUser); !ok || u.UserID != 777 || u.AccessHash != 4242 {
		t.Fatalf("bot input user: %#v", req.Bot)
	}
	if req.Query != "series a" || req.Offset != "0" || fake.resolved[0] != "kotbot" {
		t.Fatalf("request: %+v resolved %v", req, fake.resolved)
	}
	if res.QueryID != "9007199254740993" || res.NextOffset != "20" || res.CacheTime != 300 ||
		res.SwitchPM["text"] != "Open bot" || len(res.Results) != 2 {
		t.Fatalf("results: %+v", res)
	}
	a := res.Results[0]
	if a.ID != "a1" || a.Type != "article" || a.Title != "Series A" || !a.Thumb || a.Media != "" ||
		a.SendMessage["message"] != "Series A" || a.SendMessage["_"] != "BotInlineMessageText" {
		t.Fatalf("article: %+v", a)
	}
	if ents := a.SendMessage["entities"].([]any); len(ents) != 1 {
		t.Fatalf("entities: %v", ents)
	}
	btn := a.SendMessage["reply_markup"].(map[string]any)["inline_keyboard"].([]any)[0].([]any)[0].(map[string]any)
	if btn["callback_data_b64"] != base64.StdEncoding.EncodeToString([]byte{0x01, 0xfe}) {
		t.Fatalf("button: %v", btn)
	}
	v := res.Results[1]
	if v.Media != "video" || v.MimeType != "video/mp4" || v.SendMessage["message"] != "caption" {
		t.Fatalf("media result: %+v", v)
	}
}

func TestBotUIInlineBotIDNeedsCache(t *testing.T) {
	g := newBotUIClient(&fakeBotUIAPI{})
	if _, err := g.GetInlineBotResults(context.Background(), InlineQueryParams{BotID: 777, ChatID: 1}); err == nil {
		t.Fatal("uncached bot id must fail with a clear error")
	}
	if _, err := g.GetInlineBotResults(context.Background(), InlineQueryParams{Bot: "ghost", ChatID: 1}); err == nil {
		t.Fatal("username resolving to no user must fail")
	}
}

func TestBotUIInlineSend(t *testing.T) {
	fake := &fakeBotUIAPI{}
	g := newBotUIClient(fake)
	sent, err := g.SendInlineBotResult(context.Background(), InlineSendParams{
		ChatID: 555, QueryID: 9007199254740993, ResultID: "a1", ReplyToMsgID: 12, Silent: true,
	})
	if err != nil || sent.ID != 55 || sent.ChatID != 555 {
		t.Fatalf("sent: %+v %v", sent, err)
	}
	req := fake.sendReqs[0]
	if req.QueryID != 9007199254740993 || req.ID != "a1" || !req.Silent || req.RandomID == 0 {
		t.Fatalf("request: %+v", req)
	}
	if rt, ok := req.ReplyTo.(*tg.InputReplyToMessage); !ok || rt.ReplyToMsgID != 12 {
		t.Fatalf("reply_to: %#v", req.ReplyTo)
	}
}

func TestSerializeCallbackButtonBytes(t *testing.T) {
	m := SerializeReplyMarkup(&tg.ReplyInlineMarkup{Rows: []tg.KeyboardInlineButtonRow{{Buttons: []tg.KeyboardInlineButton{
		{Text: "Bin", Type: &tg.InlineButtonTypeCallback{Data: []byte{0x00, 0x80, 0xff}, RequiresPassword: true}},
		{Text: "Play", Type: &tg.InlineButtonTypeGame{}},
	}}}})
	row := m["inline_keyboard"].([]any)[0].([]any)
	b := row[0].(map[string]any)
	raw, err := base64.StdEncoding.DecodeString(b["callback_data_b64"].(string))
	if err != nil || string(raw) != "\x00\x80\xff" || b["requires_password"] != true {
		t.Fatalf("callback button: %v", b)
	}
	if _, ok := row[1].(map[string]any)["callback_game"]; !ok {
		t.Fatalf("game button: %v", row[1])
	}
}
