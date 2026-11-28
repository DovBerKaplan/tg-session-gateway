package mtproto

// fakeMTClient extensions for the bot-UI surface.

import "context"

func (f *fakeMTClient) RequestCallbackAnswer(_ context.Context, p CallbackParams) (CallbackAnswer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.callbacks = append(f.callbacks, p)
	if f.callbackTimeout {
		return CallbackAnswer{Timeout: true}, nil
	}
	return CallbackAnswer{Answered: true, Message: "pressed:" + string(p.Data), Alert: p.Game, CacheTime: 5}, nil
}

func (f *fakeMTClient) GetInlineBotResults(_ context.Context, p InlineQueryParams) (InlineResults, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inlineQueries = append(f.inlineQueries, p)
	return InlineResults{
		QueryID: "9007199254740993", NextOffset: "20", CacheTime: 300,
		Results: []InlineResult{{
			ID: "r1", Type: "article", Title: "Series A", Description: "2020",
			SendMessage: map[string]any{"_": "BotInlineMessageText", "message": "Series A"},
		}},
	}, nil
}

func (f *fakeMTClient) SendInlineBotResult(_ context.Context, p InlineSendParams) (SentMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inlineSends = append(f.inlineSends, p)
	return SentMessage{ID: 7001, ChatID: p.ChatID}, nil
}
