package mtproto

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"testing"
)

// The vectors were produced by Pyrogram 2.0.106's FileId/FileUniqueId encoders
// (the encoding kot's bot used to get the file ids it passes to edit_media).
func TestBotFileIDMatchesPyrogram(t *testing.T) {
	raw, err := os.ReadFile("testdata/botfileid_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vecs []struct {
		Type       string `json:"type"`
		DC         int    `json:"dc"`
		ID         int64  `json:"id"`
		AccessHash int64  `json:"access_hash"`
		FileRef    string `json:"file_reference"`
		SizeType   string `json:"size_type"`
		FileID     string `json:"file_id"`
		UniqueID   string `json:"unique_id"`
	}
	if err := json.Unmarshal(raw, &vecs); err != nil {
		t.Fatal(err)
	}
	if len(vecs) < 20 {
		t.Fatalf("only %d vectors", len(vecs))
	}
	for _, v := range vecs {
		ref, _ := base64.StdEncoding.DecodeString(v.FileRef)
		if got := BotFileID(v.Type, v.DC, v.ID, v.AccessHash, ref, v.SizeType); got != v.FileID {
			t.Errorf("%s id=%d: file_id\n got %s\nwant %s", v.Type, v.ID, got, v.FileID)
		}
		if got := BotFileUniqueID(v.ID); got != v.UniqueID {
			t.Errorf("%s id=%d: unique id got %s want %s", v.Type, v.ID, got, v.UniqueID)
		}
	}
	if BotFileID("nope", 2, 1, 1, nil, "") != "" {
		t.Error("unknown kind must give an empty id")
	}
}
