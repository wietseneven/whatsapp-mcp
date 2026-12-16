package whatsapp

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

func TestMediaKindFromMime(t *testing.T) {
	cases := map[string]string{
		"image/jpeg":      "image",
		"image/png":       "image",
		"image/gif":       "document",
		"image/webp":      "document",
		"video/mp4":       "video",
		"video/quicktime": "document",
		"audio/ogg":       "audio",
		"audio/mpeg":      "audio",
		"application/pdf": "document",
		"":                "document",
	}
	for mime, want := range cases {
		if got := MediaKindFromMime(mime); got != want {
			t.Errorf("%q: got %s, want %s", mime, got, want)
		}
	}
}

func TestJPEGThumbnail(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 400, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 400; x++ {
			src.Set(x, y, color.RGBA{uint8(x), uint8(y), 100, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, src); err != nil {
		t.Fatal(err)
	}

	thumb := jpegThumbnail(buf.Bytes())
	if thumb == nil {
		t.Fatal("no thumbnail")
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(thumb))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width != 72 || cfg.Height != 36 {
		t.Errorf("thumbnail is %dx%d, want 72x36", cfg.Width, cfg.Height)
	}

	if jpegThumbnail([]byte("not an image")) != nil {
		t.Error("expected nil for non-image data")
	}
}
