package chat

import (
	"encoding/base64"
	"testing"
)

func TestFileFromDataTypesAndNames(t *testing.T) {
	pdf := []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n")
	text := []byte("hello token\n")
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	cases := []struct {
		label, name, data, wantName, wantMime string
	}{
		{"data URL wins", "a.bin", "data:application/pdf;base64," + b64(pdf), "a.bin.pdf", "application/pdf"},
		{"extension when bare base64", "notes.md", b64(text), "notes.md", "text/markdown"},
		{"pdf sniffed", "", b64(pdf), "file-3.pdf", "application/pdf"},
		{"text sniffed", "", b64(text), "file-3.txt", "text/plain"},
		{"path stripped", `C:\x\y\r.csv`, b64(text), "r.csv", "text/csv"},
		{"unknown bytes left to Quick", "", b64([]byte{0, 1, 2, 3, 0xff}), "file-3", ""},
	}
	for _, c := range cases {
		got, ok := FileFromData(3, c.name, c.data)
		if !ok || got.Name != c.wantName || got.MimeType != c.wantMime {
			t.Errorf("%s: got %q %q ok=%v, want %q %q", c.label, got.Name, got.MimeType, ok, c.wantName, c.wantMime)
		}
	}
	if _, ok := FileFromData(1, "x.pdf", "data:application/pdf;base64,!!"); ok {
		t.Error("invalid base64 accepted")
	}
	if _, ok := FileFromData(1, "x.pdf", ""); ok {
		t.Error("empty file accepted")
	}
}

func TestFileFromURL(t *testing.T) {
	got, ok := FileFromURL(2, "", "https://example.com/dir/report.pdf?sig=1#x")
	if !ok || got.URL == "" || got.Name != "report.pdf" || got.MimeType != "application/pdf" {
		t.Errorf("got %+v ok=%v", got, ok)
	}
	if _, ok := FileFromURL(1, "a.pdf", "file_abc123"); ok {
		t.Error("a file id was taken for a URL")
	}
}
