package mtproto

// gotd implementations of the bot-UI surface (botui.go). The RPC subset
// sits behind botUIAPI so tests cover request assembly and the result
// mapping without Telegram, like scanAPI.

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// botUIAPI is the RPC subset the bot-UI surface uses.
type botUIAPI interface {
	MessagesGetBotCallbackAnswer(ctx context.Context, req *tg.MessagesGetBotCallbackAnswerRequest) (*tg.MessagesBotCallbackAnswer, error)
	MessagesGetInlineBotResults(ctx context.Context, req *tg.MessagesGetInlineBotResultsRequest) (*tg.MessagesBotResults, error)
	MessagesSendInlineBotResult(ctx context.Context, req *tg.MessagesSendInlineBotResultRequest) (tg.UpdatesClass, error)
	ContactsResolveUsername(ctx context.Context, req *tg.ContactsResolveUsernameRequest) (*tg.ContactsResolvedPeer, error)
}

// compile-time: the production raw client satisfies botUIAPI.
var _ botUIAPI = (*tg.Client)(nil)

// errBotUIOnBot: Telegram refuses these for bot accounts
// (BOT_METHOD_INVALID); say why before spending a round-trip.
var errBotUIOnBot = fmt.Errorf("bot-UI methods (callback, inline query/send) need a user session, not a bot session")

func (g *gotdClient) botUI() botUIAPI {
	if g.botUIFake != nil {
		return g.botUIFake
	}
	return g.raw
}

// RequestCallbackAnswer presses an inline button. BOT_RESPONSE_TIMEOUT
// (the bot never called answerCallbackQuery in time) is reported as
// Answered=false, Timeout=true — the press itself was delivered.
func (g *gotdClient) RequestCallbackAnswer(ctx context.Context, p CallbackParams) (CallbackAnswer, error) {
	if g.kind == "bot" {
		return CallbackAnswer{}, errBotUIOnBot
	}
	req := &tg.MessagesGetBotCallbackAnswerRequest{
		Peer:  g.peerFor(ctx, p.ChatID),
		MsgID: int(p.MessageID),
		Game:  p.Game,
	}
	if p.Data != nil {
		req.SetData(p.Data)
	}
	res, err := g.botUI().MessagesGetBotCallbackAnswer(ctx, req)
	if err != nil {
		if tgerr.Is(err, "BOT_RESPONSE_TIMEOUT") {
			return CallbackAnswer{Timeout: true}, nil
		}
		return CallbackAnswer{}, err
	}
	return CallbackAnswer{
		Answered: true, Message: res.Message, Alert: res.Alert,
		HasURL: res.HasURL, URL: res.URL, NativeUI: res.NativeUI, CacheTime: res.CacheTime,
	}, nil
}

// resolveBotUser builds the InputUser for an inline bot: a @username
// resolves (and fills the peer cache); a bare id needs a cached hash.
func (g *gotdClient) resolveBotUser(ctx context.Context, username string, id int64) (tg.InputUserClass, error) {
	if username != "" {
		resp, err := g.botUI().ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: username})
		if err != nil {
			return nil, err
		}
		g.cacheResponse(resp.Chats, resp.Users)
		for _, uc := range resp.Users {
			if u, ok := uc.(*tg.User); ok {
				return &tg.InputUser{UserID: u.ID, AccessHash: u.AccessHash}, nil
			}
		}
		return nil, fmt.Errorf("@%s is not a user", username)
	}
	if g.storeDB != nil {
		if e, found := g.storeDB.LookupPeer(g.alias, id); found && e.Kind == "user" && e.AccessHash != 0 {
			return &tg.InputUser{UserID: id, AccessHash: e.AccessHash}, nil
		}
	}
	return nil, fmt.Errorf("bot %d not in the peer cache; pass its @username", id)
}

// GetInlineBotResults runs one inline query page.
func (g *gotdClient) GetInlineBotResults(ctx context.Context, p InlineQueryParams) (InlineResults, error) {
	if g.kind == "bot" {
		return InlineResults{}, errBotUIOnBot
	}
	bot, err := g.resolveBotUser(ctx, p.Bot, p.BotID)
	if err != nil {
		return InlineResults{}, err
	}
	res, err := g.botUI().MessagesGetInlineBotResults(ctx, &tg.MessagesGetInlineBotResultsRequest{
		Bot: bot, Peer: g.peerFor(ctx, p.ChatID), Query: p.Query, Offset: p.Offset,
	})
	if err != nil {
		return InlineResults{}, err
	}
	g.cacheResponse(nil, res.Users)
	return serializeBotResults(res), nil
}

// SendInlineBotResult sends a chosen result (via @bot) into a chat.
func (g *gotdClient) SendInlineBotResult(ctx context.Context, p InlineSendParams) (SentMessage, error) {
	if g.kind == "bot" {
		return SentMessage{}, errBotUIOnBot
	}
	req := &tg.MessagesSendInlineBotResultRequest{
		Peer: g.peerFor(ctx, p.ChatID), RandomID: randomID(),
		QueryID: p.QueryID, ID: p.ResultID, Silent: p.Silent, HideVia: p.HideVia,
	}
	if p.ReplyToMsgID > 0 {
		req.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: int(p.ReplyToMsgID)})
	}
	updates, err := g.botUI().MessagesSendInlineBotResult(ctx, req)
	if err != nil {
		return SentMessage{}, err
	}
	return extractSentMessage(updates, p.ChatID), nil
}

func serializeBotResults(res *tg.MessagesBotResults) InlineResults {
	out := InlineResults{
		QueryID: strconv.FormatInt(res.QueryID, 10), Gallery: res.Gallery,
		NextOffset: res.NextOffset, CacheTime: res.CacheTime,
		Results: make([]InlineResult, 0, len(res.Results)),
	}
	if sp, ok := res.GetSwitchPm(); ok {
		out.SwitchPM = mapOf("text", sp.Text, "start_param", sp.StartParam)
	}
	for _, rc := range res.Results {
		out.Results = append(out.Results, serializeInlineResult(rc))
	}
	return out
}

func serializeInlineResult(rc tg.BotInlineResultClass) InlineResult {
	switch r := rc.(type) {
	case *tg.BotInlineResult:
		ir := InlineResult{
			ID: r.ID, Type: r.Type, Title: r.Title, Description: r.Description,
			URL: r.URL, Thumb: r.Thumb != nil, SendMessage: serializeInlineMessage(r.SendMessage),
		}
		if r.Content != nil {
			ir.Media = "web"
			if wd, ok := r.Content.(*tg.WebDocument); ok {
				ir.MimeType = wd.MimeType
			} else if wd, ok := r.Content.(*tg.WebDocumentNoProxy); ok {
				ir.MimeType = wd.MimeType
			}
		}
		return ir
	case *tg.BotInlineMediaResult:
		ir := InlineResult{
			ID: r.ID, Type: r.Type, Title: r.Title, Description: r.Description,
			SendMessage: serializeInlineMessage(r.SendMessage),
		}
		if _, ok := r.Photo.(*tg.Photo); ok {
			ir.Media, ir.Thumb = "photo", true
		}
		if d, ok := r.Document.(*tg.Document); ok {
			ir.Media, ir.MimeType, ir.Thumb = documentKind(d), d.MimeType, len(d.Thumbs) > 0
		}
		return ir
	}
	return InlineResult{}
}

// documentKind names a document by its attributes, Bot API style.
func documentKind(d *tg.Document) string {
	kind := "document"
	for _, a := range d.Attributes {
		switch at := a.(type) {
		case *tg.DocumentAttributeSticker:
			return "sticker"
		case *tg.DocumentAttributeAnimated:
			return "animation"
		case *tg.DocumentAttributeVideo:
			kind = "video"
		case *tg.DocumentAttributeAudio:
			if at.Voice {
				return "voice"
			}
			kind = "audio"
		}
	}
	return kind
}

// serializeInlineMessage renders the message a result would send, in
// the same message/entities/reply_markup shape as SerializeMessage.
func serializeInlineMessage(m tg.BotInlineMessageClass) map[string]any {
	if m == nil {
		return nil
	}
	var (
		text     string
		entities []tg.MessageEntityClass
		markup   tg.ReplyMarkupClass
		out      map[string]any
	)
	switch bm := m.(type) {
	case *tg.BotInlineMessageMediaAuto:
		out = mapOf("_", "BotInlineMessageMediaAuto")
		text, entities, markup = bm.Message, bm.Entities, bm.ReplyMarkup
	case *tg.BotInlineMessageText:
		out = mapOf("_", "BotInlineMessageText", "no_webpage", bm.NoWebpage)
		text, entities, markup = bm.Message, bm.Entities, bm.ReplyMarkup
	case *tg.BotInlineMessageMediaWebPage:
		out = mapOf("_", "BotInlineMessageMediaWebPage", "url", bm.URL)
		text, entities, markup = bm.Message, bm.Entities, bm.ReplyMarkup
	case *tg.BotInlineMessageMediaGeo:
		out, markup = mapOf("_", "BotInlineMessageMediaGeo"), bm.ReplyMarkup
	case *tg.BotInlineMessageMediaVenue:
		out, markup = mapOf("_", "BotInlineMessageMediaVenue", "title", bm.Title, "address", bm.Address), bm.ReplyMarkup
	case *tg.BotInlineMessageMediaContact:
		out, markup = mapOf("_", "BotInlineMessageMediaContact", "first_name", bm.FirstName, "last_name", bm.LastName), bm.ReplyMarkup
	case *tg.BotInlineMessageMediaInvoice:
		out, markup = mapOf("_", "BotInlineMessageMediaInvoice", "title", bm.Title, "description", bm.Description), bm.ReplyMarkup
	default:
		out = mapOf("_", strings.TrimPrefix(fmt.Sprintf("%T", m), "*tg."))
	}
	out["message"] = text
	if len(entities) > 0 {
		list := []any{}
		for _, e := range entities {
			if d := SerializeEntity(e); d != nil {
				list = append(list, d)
			}
		}
		out["entities"] = list
	}
	if markup != nil {
		if d := SerializeReplyMarkup(markup); d != nil {
			out["reply_markup"] = d
		}
	}
	return out
}
