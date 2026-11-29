package mtproto

import (
	"strings"
	"testing"

	"github.com/gotd/td/tg"
)

func TestSerializeMediaBotFileIDs(t *testing.T) {
	doc := &tg.Document{ID: 5, DCID: 4, AccessHash: 77, FileReference: []byte("ref"), Size: 10,
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{W: 1280, H: 720, Duration: 60}}}
	d := SerializeMedia(&tg.MessageMediaDocument{Document: doc})["document"].(map[string]any)
	if d["kind"] != "video" || d["width"] != int64(1280) ||
		d["bot_file_id"] != BotFileID("video", 4, 5, 77, []byte("ref"), "") ||
		d["file_unique_id"] != BotFileUniqueID(5) {
		t.Fatalf("video doc=%v", d)
	}
	for kind, attrs := range map[string][]tg.DocumentAttributeClass{
		"document":   nil,
		"animation":  {&tg.DocumentAttributeVideo{}, &tg.DocumentAttributeAnimated{}},
		"video_note": {&tg.DocumentAttributeVideo{RoundMessage: true}},
		"voice":      {&tg.DocumentAttributeAudio{Voice: true}},
		"audio":      {&tg.DocumentAttributeAudio{}},
	} {
		if got := pyrogramKind(&tg.Document{Attributes: attrs}); got != kind {
			t.Errorf("kind %s: got %s", kind, got)
		}
	}
	photo := &tg.Photo{ID: 9, DCID: 2, AccessHash: 3, FileReference: []byte("r"),
		Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "m", Size: 10}, &tg.PhotoSize{Type: "y", Size: 900},
			&tg.PhotoStrippedSize{Type: "i"}}}
	p := SerializeMedia(&tg.MessageMediaPhoto{Photo: photo})["photo"].(map[string]any)
	if p["bot_file_id"] != BotFileID("photo", 2, 9, 3, []byte("r"), "y") {
		t.Fatalf("photo=%v", p)
	}
}

func TestGetMediaREST(t *testing.T) {
	fake := &fakeMTClient{}
	fake.getMessagesFn = func(chatID int64, ids []int64) ([]map[string]any, error) {
		if chatID != -1001 {
			t.Errorf("chat %d", chatID)
		}
		vid := SerializeMedia(&tg.MessageMediaDocument{Document: &tg.Document{ID: 5, DCID: 2, AccessHash: 7,
			FileReference: []byte{1, 2}, MimeType: "video/mp4", Size: 99,
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "a.mkv"},
				&tg.DocumentAttributeVideo{W: 1, H: 2, Duration: 3}}}})
		return []map[string]any{
			{"_": "Message", "id": int64(10), "message": "cap", "media": vid},
			{"_": "Message", "id": int64(11), "message": "text only"},
			// 12 is gone: omitted by get_messages
		}, nil
	}
	app, ts := newTestApp(t, fake, t.TempDir())
	regADM(t, ts.URL, "bot1")
	waitLive(t, app, fake, "bot1")

	code, body := mtDo(t, "POST", ts.URL, "/v1/sessions/bot1/messages/get",
		`{"chat_id":-1001,"message_ids":[10,11,12]}`, itestAPP)
	if code != 200 || body["ok"] != true {
		t.Fatalf("code=%d %v", code, body)
	}
	media := body["result"].(map[string]any)["media"].([]any)
	if len(media) != 3 {
		t.Fatalf("media=%v", media)
	}
	m0 := media[0].(map[string]any)
	if m0["empty"] != false || m0["kind"] != "video" || m0["caption"] != "cap" ||
		m0["file_name"] != "a.mkv" || m0["mime_type"] != "video/mp4" || m0["size"] != float64(99) ||
		m0["duration"] != float64(3) || m0["width"] != float64(1) ||
		m0["file_id"] != BotFileID("video", 2, 5, 7, []byte{1, 2}, "") ||
		m0["file_unique_id"] != BotFileUniqueID(5) {
		t.Fatalf("m0=%v", m0)
	}
	for i, id := range []float64{11, 12} {
		m := media[i+1].(map[string]any)
		if m["id"] != id || m["empty"] != true || m["file_id"] != nil {
			t.Errorf("empty descriptor %v", m)
		}
	}

	for _, bad := range []string{`{"message_ids":[1]}`, `{"chat_id":-1001}`,
		`{"chat_id":-1001,"message_ids":[` + strings.TrimSuffix(strings.Repeat("1,", 101), ",") + `]}`} {
		if code, _ := mtDo(t, "POST", ts.URL, "/v1/sessions/bot1/messages/get", bad, itestAPP); code != 500 {
			t.Errorf("bad input %.30s: code %d", bad, code)
		}
	}
	if code, _ := mtDo(t, "POST", ts.URL, "/v1/sessions/bot1/messages/get", `{}`, "wrong"); code != 401 {
		t.Errorf("unauthenticated: %d", code)
	}
}
