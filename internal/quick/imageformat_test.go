package quick

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"quick2api/internal/chat"
)

// tinyWebP is a 3x2 lossless WebP: opaque red except a half-transparent blue
// pixel at (2,1).
const tinyWebP = "UklGRiQAAABXRUJQVlA4TBcAAAAvAkAAEA8Q+z//D/yPCgSStnjbH9H/4AA="

func TestUploadableImageReencodesWebPAsPNG(t *testing.T) {
	webp, err := base64.StdEncoding.DecodeString(tinyWebP)
	if err != nil {
		t.Fatal(err)
	}
	for _, declared := range []string{"image/webp", "", "application/octet-stream"} {
		data, mimeType, err := uploadableImage(webp, declared)
		if err != nil {
			t.Fatalf("declared %q: %v", declared, err)
		}
		if mimeType != "image/png" {
			t.Fatalf("declared %q: mime %q", declared, mimeType)
		}
		decoded, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("declared %q: output is not PNG: %v", declared, err)
		}
		if got := decoded.Bounds().Size(); got != image.Pt(3, 2) {
			t.Fatalf("size %v", got)
		}
		if px := color.NRGBAModel.Convert(decoded.At(0, 0)).(color.NRGBA); px != (color.NRGBA{R: 255, A: 255}) {
			t.Fatalf("pixel (0,0) = %v", px)
		}
		if px := color.NRGBAModel.Convert(decoded.At(2, 1)).(color.NRGBA); px != (color.NRGBA{B: 255, A: 128}) {
			t.Fatalf("pixel (2,1) = %v", px)
		}
	}
}

func TestUploadableImageKeepsAcceptedTypes(t *testing.T) {
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	for declared, want := range map[string]string{
		"image/png":            "image/png",
		"IMAGE/PNG; charset=x": "image/png",
		"image/jpeg":           "image/jpeg",
		"image/jpg":            "image/jpeg",
	} {
		data := jpg.Bytes()
		if want == "image/png" {
			data = testPNG(t)
		}
		out, mimeType, err := uploadableImage(data, declared)
		if err != nil || mimeType != want || !bytes.Equal(out, data) {
			t.Fatalf("declared %q: mime=%q err=%v changed=%v", declared, mimeType, err, !bytes.Equal(out, data))
		}
	}
}

func TestUploadableImageRejectsUndecodableTypes(t *testing.T) {
	_, _, err := uploadableImage([]byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`), "image/svg+xml")
	if err == nil || !strings.Contains(err.Error(), "image/svg+xml") || !strings.Contains(err.Error(), imageTypes) {
		t.Fatalf("err = %v", err)
	}
}

// The bytes decide the type an image goes up as: a GIF declared as PNG is
// converted, a JPEG declared as PNG goes up unchanged as the JPEG it is.
func TestUploadableImageGoesUpAsWhatItsBytesAre(t *testing.T) {
	var picture bytes.Buffer
	if err := gif.Encode(&picture, image.NewPaletted(image.Rect(0, 0, 4, 4), color.Palette{color.Black, color.White}), nil); err != nil {
		t.Fatal(err)
	}
	out, mimeType, err := uploadableImage(picture.Bytes(), "image/png")
	if err != nil || mimeType != "image/png" {
		t.Fatalf("GIF declared as PNG: mime=%q err=%v", mimeType, err)
	}
	if _, err := png.Decode(bytes.NewReader(out)); err != nil {
		t.Fatalf("a GIF declared as PNG must be converted: %v", err)
	}
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	out, mimeType, err = uploadableImage(jpg.Bytes(), "image/png")
	if err != nil || mimeType != "image/jpeg" || !bytes.Equal(out, jpg.Bytes()) {
		t.Fatalf("JPEG declared as PNG: mime=%q err=%v changed=%v", mimeType, err, !bytes.Equal(out, jpg.Bytes()))
	}
}

// silentWAV is half a second of 16 kHz mono silence: what a client sent as an
// "image" in production, to see whether the API takes audio.
func silentWAV() []byte {
	samples := make([]byte, 16000)
	wav := []byte("RIFF")
	wav = binary.LittleEndian.AppendUint32(wav, uint32(36+len(samples)))
	wav = append(wav, "WAVEfmt "...)
	wav = binary.LittleEndian.AppendUint32(wav, 16)
	wav = binary.LittleEndian.AppendUint16(wav, 1) // PCM
	wav = binary.LittleEndian.AppendUint16(wav, 1) // mono
	wav = binary.LittleEndian.AppendUint32(wav, 16000)
	wav = binary.LittleEndian.AppendUint32(wav, 32000)
	wav = binary.LittleEndian.AppendUint16(wav, 2)
	wav = binary.LittleEndian.AppendUint16(wav, 16)
	wav = append(wav, "data"...)
	wav = binary.LittleEndian.AppendUint32(wav, uint32(len(samples)))
	return append(wav, samples...)
}

// A turn is refused before it reaches Quick only when the request itself
// shows that none of its attachments can be sent; anything that might still
// go through, and any turn that answers tool calls, runs.
func TestCheckAttachmentsRefusesOnlyATurnNothingOfWhichCanBeSent(t *testing.T) {
	wav := silentWAV()
	good := testPNG(t)
	hugeGIF := []byte("GIF89a")
	hugeGIF = binary.LittleEndian.AppendUint16(hugeGIF, 20000)
	hugeGIF = binary.LittleEndian.AppendUint16(hugeGIF, 20000)
	hugeGIF = append(hugeGIF, 0, 0, 0)
	text := chat.Block{Type: "text", Text: "Ответь одним словом: ok"}
	ask := []chat.Message{{Role: "user", Blocks: []chat.Block{text}}}
	call := chat.Message{Role: "assistant", Blocks: []chat.Block{{Type: "tool_use", ID: "toolu_1", Name: "shot"}}}
	result := chat.Block{Type: "tool_result", ToolUseID: "toolu_1", Content: []chat.Block{{Type: "text", Text: "done"}}}
	audio := chat.Image{Name: "image-1.png", MimeType: "audio/wav", Data: wav}

	for name, c := range map[string]struct {
		messages []chat.Message
		images   []chat.Image
		want     []string // each reason's start; nil when the turn runs
	}{
		"audio sent as an image": {ask, []chat.Image{audio}, []string{"attachment 1: unsupported image type audio/wav (send " + imageTypes + ")"}},
		"audio declared as PNG":  {ask, []chat.Image{{MimeType: "image/png", Data: wav}}, []string{"attachment 1: the image/png image is corrupt or truncated"}},
		"every one refused": {ask, []chat.Image{audio, {MimeType: "image/gif", Data: hugeGIF}},
			[]string{"attachment 1: unsupported image type audio/wav", "attachment 2: image/gif image of 20000x20000 is too large"}},
		"one can be sent":         {ask, []chat.Image{audio, {MimeType: "image/png", Data: good}}, nil},
		"cut off after a header":  {ask, []chat.Image{{MimeType: "image/png", Data: good[:len(good)/2]}}, nil},
		"an image to download":    {ask, []chat.Image{{Name: "image-1.png", URL: "https://example.com/a.wav"}}, nil},
		"a document":              {ask, []chat.Image{{Name: "a.wav", MimeType: "audio/wav", Data: wav, File: true}}, nil},
		"no attachments":          {ask, nil, nil},
		"answering a tool call":   {[]chat.Message{ask[0], call, {Role: "user", Blocks: []chat.Block{result, text}}}, []chat.Image{audio}, nil},
		"results before the text": {[]chat.Message{ask[0], call, {Role: "user", Blocks: []chat.Block{result}}, {Role: "user", Blocks: []chat.Block{text}}}, []chat.Image{audio}, nil},
	} {
		got := CheckAttachments(chat.Request{Messages: c.messages, Images: c.images})
		if len(got) != len(c.want) {
			t.Errorf("%s: got %q, want %d reasons", name, got, len(c.want))
			continue
		}
		for i := range got {
			if !strings.HasPrefix(got[i], c.want[i]) {
				t.Errorf("%s: reason %d = %q, want it to start with %q", name, i+1, got[i], c.want[i])
			}
		}
	}
}

func TestUploadableImageRefusesHugeCanvasBeforeDecoding(t *testing.T) {
	// A bare GIF header declaring a 20000x20000 screen: decoding it would
	// allocate 1.6 GB.
	header := []byte("GIF89a")
	header = binary.LittleEndian.AppendUint16(header, 20000)
	header = binary.LittleEndian.AppendUint16(header, 20000)
	header = append(header, 0, 0, 0)
	_, _, err := uploadableImage(header, "image/gif")
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v", err)
	}
}
