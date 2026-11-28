package mtproto

// The bot-UI surface: what a USER session does to someone else's bot —
// press an inline button (messages.getBotCallbackAnswer), run an inline
// query (messages.getInlineBotResults) and send one of its results
// (messages.sendInlineBotResult). Bot sessions cannot call these
// (Telegram answers BOT_METHOD_INVALID); they exist for black-box
// probes and user-side automation. REST aliases: /callback,
// /inline/query, /inline/send (app.go).

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// CallbackParams is request_callback_answer: the message carrying the
// keyboard and the button's raw callback data (or the game flag).
type CallbackParams struct {
	ChatID    int64
	MessageID int64
	Data      []byte
	Game      bool
}

// CallbackAnswer is the bot's answerCallbackQuery as the pressing user
// sees it. Answered=false + Timeout=true is Telegram's
// BOT_RESPONSE_TIMEOUT: the press reached the bot but the bot did not
// answer in time — not an error (the bot may still edit or reply).
type CallbackAnswer struct {
	Answered  bool   `json:"answered"`
	Timeout   bool   `json:"timeout"`
	Message   string `json:"message"`
	Alert     bool   `json:"alert"`
	HasURL    bool   `json:"has_url"`
	URL       string `json:"url"`
	NativeUI  bool   `json:"native_ui"`
	CacheTime int    `json:"cache_time"`
}

// InlineQueryParams is get_inline_bot_results. Bot is a @username
// (resolved, hash cached) or BotID a peer-cached user id.
type InlineQueryParams struct {
	Bot    string
	BotID  int64
	ChatID int64
	Query  string
	Offset string
}

// InlineResults is messages.botResults. QueryID is a string: it is a
// random int64 and a JSON number would lose precision in most clients
// (this gateway's own body decoding included).
type InlineResults struct {
	QueryID    string         `json:"query_id"`
	Gallery    bool           `json:"gallery"`
	NextOffset string         `json:"next_offset"`
	CacheTime  int            `json:"cache_time"`
	SwitchPM   map[string]any `json:"switch_pm,omitempty"`
	Results    []InlineResult `json:"results"`
}

// InlineResult is one botInlineResult / botInlineMediaResult. Media is
// the attached media kind ("" for a plain article): photo, video,
// audio, voice, sticker, animation, document, or web (Content).
type InlineResult struct {
	ID          string         `json:"id"`
	Type        string         `json:"type"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	URL         string         `json:"url,omitempty"`
	Thumb       bool           `json:"thumb"`
	Media       string         `json:"media,omitempty"`
	MimeType    string         `json:"mime_type,omitempty"`
	SendMessage map[string]any `json:"send_message,omitempty"`
}

// InlineSendParams is send_inline_bot_result.
type InlineSendParams struct {
	ChatID       int64
	QueryID      int64
	ResultID     string
	ReplyToMsgID int64
	Silent       bool
	HideVia      bool
}

func adaptRequestCallbackAnswer(ctx context.Context, c Client, args map[string]any) (any, error) {
	chatID, ok := argPeerRef(args)
	if !ok {
		return nil, fmt.Errorf("chat_id or channel_id required")
	}
	msgID, ok := argInt(args, "message_id")
	if !ok || msgID <= 0 {
		return nil, fmt.Errorf("message_id required")
	}
	p := CallbackParams{ChatID: chatID, MessageID: msgID, Game: argBool(args, "game")}
	switch {
	case argStr(args, "data") != "":
		raw, err := base64.StdEncoding.DecodeString(argStr(args, "data"))
		if err != nil {
			return nil, fmt.Errorf("data must be base64 (the button's callback_data_b64): %w", err)
		}
		p.Data = raw
	case argStr(args, "callback_data") != "":
		// convenience for UTF-8 data; binary data must use base64 "data"
		p.Data = []byte(argStr(args, "callback_data"))
	case !p.Game:
		return nil, fmt.Errorf("data (base64 callback data), callback_data or game required")
	}
	return c.RequestCallbackAnswer(ctx, p)
}

func adaptGetInlineBotResults(ctx context.Context, c Client, args map[string]any) (any, error) {
	p := InlineQueryParams{
		Bot:    strings.TrimPrefix(argStr(args, "bot"), "@"),
		Query:  argStr(args, "query"),
		Offset: argStr(args, "offset"),
	}
	if p.Bot == "" {
		id, ok := argInt(args, "bot_id", "bot")
		if !ok || id <= 0 {
			return nil, fmt.Errorf("bot (@username) or bot_id required")
		}
		p.BotID = id
	} else if isAllDigits(p.Bot) {
		id, _ := strconv.ParseInt(p.Bot, 10, 64)
		p.Bot, p.BotID = "", id
	}
	chatID, ok := argPeerRef(args)
	if !ok {
		return nil, fmt.Errorf("chat_id or channel_id required (the chat the query is typed in)")
	}
	p.ChatID = chatID
	return c.GetInlineBotResults(ctx, p)
}

func adaptSendInlineBotResult(ctx context.Context, c Client, args map[string]any) (any, error) {
	chatID, ok := argPeerRef(args)
	if !ok {
		return nil, fmt.Errorf("chat_id or channel_id required")
	}
	qid, err := argQueryID(args["query_id"])
	if err != nil {
		return nil, err
	}
	rid := argStr(args, "result_id")
	if rid == "" {
		rid = argStr(args, "id")
	}
	if rid == "" {
		return nil, fmt.Errorf("result_id required")
	}
	p := InlineSendParams{
		ChatID: chatID, QueryID: qid, ResultID: rid,
		Silent: argBool(args, "disable_notification"), HideVia: argBool(args, "hide_via"),
	}
	if r, ok := argInt(args, "reply_to_message_id"); ok {
		p.ReplyToMsgID = r
	}
	return c.SendInlineBotResult(ctx, p)
}

// argQueryID accepts the string form get_inline_bot_results returns; a
// JSON number is only trusted while float64 still holds it exactly.
func argQueryID(v any) (int64, error) {
	switch n := v.(type) {
	case string:
		id, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("query_id must be an integer string: %w", err)
		}
		return id, nil
	case float64:
		if math.Abs(n) >= 1<<53 || n != math.Trunc(n) {
			return 0, fmt.Errorf("query_id lost precision as a JSON number; send it as the string get_inline_bot_results returned")
		}
		return int64(n), nil
	case int64:
		return n, nil
	case int:
		return int64(n), nil
	}
	return 0, fmt.Errorf("query_id required")
}
