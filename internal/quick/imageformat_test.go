package quick

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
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
	if err == nil || !strings.Contains(err.Error(), "image/svg+xml") || !strings.Contains(err.Error(), "PNG and JPEG") {
		t.Fatalf("err = %v", err)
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
