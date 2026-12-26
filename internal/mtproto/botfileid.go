package mtproto

import (
	"encoding/base64"
	"encoding/binary"
)

// Bot API file ids (the string a bot passes as sendVideo/editMessageMedia
// "media", and reads back in Message.video.file_id) are the TDLib/Pyrogram
// binary format, not an MTProto notion: little-endian
//
//	int32 type|flags, int32 dc, [bytes file_reference], int64 id, int64 access_hash,
//	[photo: int64 volume_id, int32 thumbnail_source, int32 thumbnail_file_type,
//	 int32 thumbnail_size, int32 local_id | other: int32 minor, int32 major], int8 minor, int8 major
//
// zero-run-length encoded and URL-safe base64 without padding. A file id is only
// good for the account that read the document: access_hash and file_reference are
// minted per requesting account. A bot can therefore only use ids built from what
// ITS OWN session (the same bot token) read; ids built from a user session are
// rejected by the Bot API ("wrong file identifier").

const (
	fileTypePhoto     = 2
	fileTypeVoice     = 3
	fileTypeVideo     = 4
	fileTypeDocument  = 5
	fileTypeSticker   = 8
	fileTypeAudio     = 9
	fileTypeAnimation = 10
	fileTypeVideoNote = 13

	fileRefFlag = 1 << 25

	fileIDMinor = 30
	fileIDMajor = 4
)

var botFileTypes = map[string]int32{
	"photo": fileTypePhoto, "voice": fileTypeVoice, "video": fileTypeVideo,
	"document": fileTypeDocument, "sticker": fileTypeSticker, "audio": fileTypeAudio,
	"animation": fileTypeAnimation, "video_note": fileTypeVideoNote,
}

// BotFileID encodes the Bot API file id of a document (kind video, document, audio,
// voice, animation, video_note, sticker) or, for kind "photo", of a photo whose
// largest size has type sizeType. "" when the kind is unknown.
func BotFileID(kind string, dc int, id, accessHash int64, fileRef []byte, sizeType string) string {
	ft, ok := botFileTypes[kind]
	if !ok {
		return ""
	}
	if len(fileRef) > 0 {
		ft |= fileRefFlag
	}
	var b []byte
	b = binary.LittleEndian.AppendUint32(b, uint32(ft))
	b = binary.LittleEndian.AppendUint32(b, uint32(int32(dc)))
	if len(fileRef) > 0 {
		b = append(b, tlBytes(fileRef)...)
	}
	b = binary.LittleEndian.AppendUint64(b, uint64(id))
	b = binary.LittleEndian.AppendUint64(b, uint64(accessHash))
	if kind == "photo" {
		var st byte = 'y'
		if sizeType != "" {
			st = sizeType[0]
		}
		b = binary.LittleEndian.AppendUint64(b, 0)             // volume_id
		b = binary.LittleEndian.AppendUint32(b, 1)             // ThumbnailSource.THUMBNAIL
		b = binary.LittleEndian.AppendUint32(b, fileTypePhoto) // thumbnail file type
		b = binary.LittleEndian.AppendUint32(b, uint32(st))    // thumbnail size letter
		b = binary.LittleEndian.AppendUint32(b, 0)             // local_id
	} else if len(fileRef) == 0 {
		// Pyrogram quirk: without a file reference the (unflagged) type is a member of
		// its DOCUMENT_TYPES set, which writes the version pair once more, as int32s
		b = binary.LittleEndian.AppendUint32(b, fileIDMinor)
		b = binary.LittleEndian.AppendUint32(b, fileIDMajor)
	}
	b = append(b, fileIDMinor, fileIDMajor)
	return base64.RawURLEncoding.EncodeToString(rleZero(b))
}

// BotFileUniqueID is the file_unique_id: stable across bots and sessions.
func BotFileUniqueID(id int64) string {
	b := binary.LittleEndian.AppendUint32(nil, 2) // FileUniqueType.DOCUMENT (photos use it too)
	b = binary.LittleEndian.AppendUint64(b, uint64(id))
	return base64.RawURLEncoding.EncodeToString(rleZero(b))
}

// tlBytes is TL string/bytes framing: 1-byte length (or 0xFE + 3 bytes), data, pad to 4.
func tlBytes(v []byte) []byte {
	var out []byte
	if len(v) <= 253 {
		out = append(out, byte(len(v)))
	} else {
		out = append(out, 254, byte(len(v)), byte(len(v)>>8), byte(len(v)>>16))
	}
	out = append(out, v...)
	for len(out)%4 != 0 {
		out = append(out, 0)
	}
	return out
}

func rleZero(s []byte) []byte {
	var r []byte
	n := 0
	for _, c := range s {
		if c == 0 {
			n++
			continue
		}
		if n > 0 {
			r = append(r, 0, byte(n))
			n = 0
		}
		r = append(r, c)
	}
	if n > 0 {
		r = append(r, 0, byte(n))
	}
	return r
}
