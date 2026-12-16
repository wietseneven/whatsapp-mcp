package whatsapp

import (
	"bytes"
	"context"
	"fmt"
	"image"
	_ "image/gif" // register decoders for image.DecodeConfig / image.Decode
	"image/jpeg"
	_ "image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"whatsapp-mcp/storage"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// OutgoingMedia describes a file to send to a chat.
type OutgoingMedia struct {
	Data      []byte
	MimeType  string // detected from Data when empty
	FileName  string // shown for documents; also used to keep the local copy recognisable
	Caption   string
	Kind      string // image, video, audio, document; derived from MimeType when empty
	VoiceNote bool   // send audio as a voice note (push-to-talk); needs audio/ogg with opus
}

// SentMedia is what SendMediaMessage reports back.
type SentMedia struct {
	MessageID string
	Kind      string
	MimeType  string
	Size      int
}

// MediaKindFromMime maps a MIME type to the kind of WhatsApp message used to send it.
func MediaKindFromMime(mime string) string {
	switch {
	case mime == "image/jpeg", mime == "image/png":
		return "image"
	case mime == "video/mp4", mime == "video/3gpp":
		return "video"
	case strings.HasPrefix(mime, "audio/"):
		return "audio"
	default:
		// gif, webp, quicktime and everything else: WhatsApp only renders the formats
		// above inline, so anything else goes as a document and arrives unchanged.
		return "document"
	}
}

// SendMediaMessage uploads a file to WhatsApp and sends it to a chat as an image, video,
// audio or document message. The sent file is also stored locally, like received media.
func (c *Client) SendMediaMessage(ctx context.Context, chatJID string, m OutgoingMedia) (*SentMedia, error) {
	if len(m.Data) == 0 {
		return nil, fmt.Errorf("file is empty")
	}
	targetJID, err := types.ParseJID(chatJID)
	if err != nil {
		return nil, fmt.Errorf("invalid chat JID: %w", err)
	}

	mime := strings.ToLower(strings.TrimSpace(strings.SplitN(m.MimeType, ";", 2)[0]))
	if mime == "" || mime == "application/octet-stream" {
		mime = strings.SplitN(http.DetectContentType(m.Data), ";", 2)[0]
	}
	kind := m.Kind
	if kind == "" {
		kind = MediaKindFromMime(mime)
	}
	if m.VoiceNote {
		kind = "audio"
		if mime != "audio/ogg" {
			return nil, fmt.Errorf("a voice note must be audio/ogg (opus), got %s", mime)
		}
		mime = "audio/ogg; codecs=opus"
	}

	var appMedia whatsmeow.MediaType
	switch kind {
	case "image":
		appMedia = whatsmeow.MediaImage
	case "video":
		appMedia = whatsmeow.MediaVideo
	case "audio":
		appMedia = whatsmeow.MediaAudio
	case "document":
		appMedia = whatsmeow.MediaDocument
	default:
		return nil, fmt.Errorf("unknown media type %q (use image, video, audio or document)", kind)
	}

	up, err := c.wa.Upload(ctx, m.Data, appMedia)
	if err != nil {
		return nil, fmt.Errorf("upload failed: %w", err)
	}

	size := uint64(len(m.Data))
	msg := &waE2E.Message{}
	var width, height *int
	switch kind {
	case "image":
		img := &waE2E.ImageMessage{
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileEncSHA256: up.FileEncSHA256,
			FileSHA256:    up.FileSHA256,
			FileLength:    proto.Uint64(size),
			Mimetype:      proto.String(mime),
		}
		if m.Caption != "" {
			img.Caption = proto.String(m.Caption)
		}
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(m.Data)); err == nil {
			img.Width = proto.Uint32(uint32(cfg.Width))
			img.Height = proto.Uint32(uint32(cfg.Height))
			width, height = intPtr(cfg.Width), intPtr(cfg.Height)
		}
		if thumb := jpegThumbnail(m.Data); thumb != nil {
			img.JPEGThumbnail = thumb
		}
		msg.ImageMessage = img
	case "video":
		vid := &waE2E.VideoMessage{
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileEncSHA256: up.FileEncSHA256,
			FileSHA256:    up.FileSHA256,
			FileLength:    proto.Uint64(size),
			Mimetype:      proto.String(mime),
		}
		if m.Caption != "" {
			vid.Caption = proto.String(m.Caption)
		}
		msg.VideoMessage = vid
	case "audio":
		msg.AudioMessage = &waE2E.AudioMessage{
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileEncSHA256: up.FileEncSHA256,
			FileSHA256:    up.FileSHA256,
			FileLength:    proto.Uint64(size),
			Mimetype:      proto.String(mime),
			PTT:           proto.Bool(m.VoiceNote),
		}
	case "document":
		name := m.FileName
		if name == "" {
			name = "file" + mimeToExtension(mime)
		}
		doc := &waE2E.DocumentMessage{
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileEncSHA256: up.FileEncSHA256,
			FileSHA256:    up.FileSHA256,
			FileLength:    proto.Uint64(size),
			Mimetype:      proto.String(mime),
			FileName:      proto.String(name),
			Title:         proto.String(name),
		}
		if m.Caption != "" {
			// a document only shows its caption when wrapped like this
			doc.Caption = proto.String(m.Caption)
			msg.DocumentWithCaptionMessage = &waE2E.FutureProofMessage{
				Message: &waE2E.Message{DocumentMessage: doc},
			}
		} else {
			msg.DocumentMessage = doc
		}
	}

	resp, err := c.wa.SendMessage(ctx, targetJID, msg)
	if err != nil {
		return nil, err
	}

	msgType := kind
	if kind == "audio" && m.VoiceNote {
		msgType = c.getMessageType(msg)
	}
	if err := c.store.SaveMessage(storage.Message{
		ID:          resp.ID,
		ChatJID:     chatJID,
		SenderJID:   resp.Sender.String(),
		Text:        m.Caption,
		Timestamp:   resp.Timestamp,
		IsFromMe:    true,
		MessageType: msgType,
	}); err != nil {
		c.log.Warnf("sent media %s but failed to store message: %v", resp.ID, err)
	}

	c.storeSentMedia(resp.ID, m, mime, up, width, height)

	return &SentMedia{MessageID: resp.ID, Kind: kind, MimeType: mime, Size: len(m.Data)}, nil
}

// storeSentMedia keeps a local copy of a sent file and its metadata, so the sent message
// shows its media like a received one. Failures are logged; the message is already sent.
func (c *Client) storeSentMedia(msgID string, m OutgoingMedia, mime string, up whatsmeow.UploadResponse, width, height *int) {
	now := time.Now()
	mime = strings.TrimSpace(strings.SplitN(mime, ";", 2)[0])
	meta := storage.MediaMetadata{
		MessageID:      msgID,
		FileName:       m.FileName,
		FileSize:       int64(len(m.Data)),
		MimeType:       mime,
		Width:          width,
		Height:         height,
		MediaKey:       up.MediaKey,
		DirectPath:     up.DirectPath,
		FileSHA256:     up.FileSHA256,
		FileEncSHA256:  up.FileEncSHA256,
		DownloadStatus: "pending",
	}

	fullPath, err := c.generateMediaFilePath(&meta)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(fullPath), 0755)
	}
	if err == nil {
		err = os.WriteFile(fullPath, m.Data, 0644)
	}
	if err == nil {
		var rel string
		rel, err = filepath.Rel(c.mediaConfig.StoragePath, fullPath)
		if err == nil {
			meta.FilePath = rel
			meta.DownloadStatus = "downloaded"
			meta.DownloadTimestamp = &now
		}
	}
	if err != nil {
		c.log.Warnf("sent media %s but failed to keep a local copy: %v", msgID, err)
	}

	if err := c.mediaStore.SaveMediaMetadata(meta); err != nil {
		c.log.Warnf("sent media %s but failed to store its metadata: %v", msgID, err)
	}
}

// jpegThumbnail makes a small JPEG preview (longest side 72px), which WhatsApp shows
// while the full image loads. It returns nil when the image cannot be decoded.
func jpegThumbnail(data []byte) []byte {
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w == 0 || h == 0 {
		return nil
	}
	const maxSide = 72
	tw, th := maxSide, maxSide
	if w > h {
		th = max(1, h*maxSide/w)
	} else {
		tw = max(1, w*maxSide/h)
	}
	dst := image.NewRGBA(image.Rect(0, 0, tw, th))
	for y := 0; y < th; y++ {
		for x := 0; x < tw; x++ {
			dst.Set(x, y, src.At(b.Min.X+x*w/tw, b.Min.Y+y*h/th))
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 70}); err != nil {
		return nil
	}
	return buf.Bytes()
}
