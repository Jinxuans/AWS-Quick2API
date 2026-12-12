package convlog

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openForMedia(t *testing.T, now func() time.Time, content time.Duration) (*Logger, string) {
	t.Helper()
	root := t.TempDir()
	l, err := open(root, 14*24*time.Hour, now, WithContentRetention(content))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return l, root
}

func mediaFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	_ = filepath.WalkDir(filepath.Join(root, mediaDir), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	return files
}

// An attachment is stored under the digest of its bytes, read back by that
// digest alone, and stored once however often it arrives.
func TestStoreMediaNamesFileByDigestAndDeduplicates(t *testing.T) {
	l, root := openForMedia(t, time.Now, time.Hour)
	data := []byte("\x89PNG\r\n\x1a\nbytes")
	digest := MediaDigest(data)

	if err := l.StoreMedia(digest, "image/png", "shot.png", data); err != nil {
		t.Fatal(err)
	}
	// The same bytes under another name and type are the same file.
	if err := l.StoreMedia(digest, "application/pdf", "other.pdf", data); err != nil {
		t.Fatal(err)
	}
	files := mediaFiles(t, root)
	if len(files) != 1 || filepath.Base(files[0]) != digest+".png" {
		t.Fatalf("expected one file %s.png, got %v", digest, files)
	}
	path, ext, err := l.MediaPath(digest)
	if err != nil || ext != "png" {
		t.Fatalf("MediaPath = %q %q %v", path, ext, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(data) {
		t.Fatalf("stored bytes differ: %q %v", got, err)
	}
	if !l.RetainMedia(digest) {
		t.Fatal("a stored attachment must be retained")
	}
	if l.RetainMedia(MediaDigest([]byte("never stored"))) {
		t.Fatal("an unknown attachment cannot be retained")
	}
}

// Nothing but a lowercase sha256 reaches the file system, and an oversized
// attachment is refused rather than stored.
func TestStoreMediaRefusesBadDigestsAndOversizedData(t *testing.T) {
	l, root := openForMedia(t, time.Now, time.Hour)
	for _, bad := range []string{"", "abc", "../../etc/passwd", strings.Repeat("A", 64), strings.Repeat("g", 64), strings.Repeat("a", 63) + "/"} {
		if err := l.StoreMedia(bad, "image/png", "", []byte("x")); !errors.Is(err, ErrBadMediaDigest) {
			t.Errorf("StoreMedia(%q) = %v, want ErrBadMediaDigest", bad, err)
		}
		if _, _, err := l.MediaPath(bad); !errors.Is(err, ErrBadMediaDigest) {
			t.Errorf("MediaPath(%q) = %v, want ErrBadMediaDigest", bad, err)
		}
	}
	big := make([]byte, MaxMediaBytes+1)
	if err := l.StoreMedia(MediaDigest(big), "image/png", "", big); !errors.Is(err, ErrMediaTooLarge) {
		t.Fatalf("an oversized attachment: %v", err)
	}
	if files := mediaFiles(t, root); len(files) != 0 {
		t.Fatalf("nothing should be stored: %v", files)
	}
	if _, _, err := l.MediaPath(MediaDigest([]byte("x"))); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unstored digest: %v", err)
	}
}

// A nil logger is a disabled one: nothing is stored and nothing found.
func TestNilLoggerMediaIsInert(t *testing.T) {
	var l *Logger
	if err := l.StoreMedia(MediaDigest([]byte("x")), "image/png", "", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if l.RetainMedia(MediaDigest([]byte("x"))) {
		t.Fatal("a disabled logger holds nothing")
	}
	if _, _, err := l.MediaPath(MediaDigest([]byte("x"))); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	var turn *Turn
	if err := turn.StoreMedia(MediaDigest([]byte("x")), "", "", nil); err != nil || turn.RetainMedia(MediaDigest([]byte("x"))) {
		t.Fatal("a nil turn must be inert")
	}
}

// How a stored file is named decides how the console serves it. Only the
// bytes make a file a picture it shows in place; any other file takes its
// name's extension, cleaned up, then the type of its bytes, then its declared
// type, and a name that could carry a path or odd characters gives "bin".
func TestMediaExt(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	jpg := []byte("\xff\xd8\xff\xe0\x00\x10JFIF")
	gif := []byte("GIF89a\x01\x00\x01\x00")
	webp := []byte("RIFF\x1a\x00\x00\x00WEBPVP8L")
	wav := []byte("RIFF\x24\x3e\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00")
	pdf := []byte("%PDF-1.4\n")
	zip := []byte("PK\x03\x04\x14\x00")
	text := []byte("plain words")
	cases := []struct {
		data             []byte
		mime, name, want string
	}{
		{png, "image/png", "a.jpg", "png"},
		{jpg, "image/jpeg", "", "jpg"},
		{jpg, "image/jpg", "", "jpg"},
		{gif, "image/gif", "", "gif"},
		{webp, "image/webp", "", "webp"},
		{png, "IMAGE/PNG; charset=binary", "", "png"},
		{png, "", "", "png"},
		// A picture's type or name is no picture without its bytes.
		{wav, "audio/wav", "image-1.png", "wav"},
		{wav, "image/png", "image-1.png", "wav"},
		{text, "image/png", "image-1.png", "bin"},
		{text, "image/jpeg", "photo.JPEG", "bin"},
		// Other files go by their name, then their bytes, then their type.
		{zip, "", "report.docx", "docx"},
		{zip, "", "", "zip"},
		{pdf, "application/pdf", "report", "pdf"},
		{text, "application/pdf", "report", "pdf"},
		{text, "image/tiff", "image-2.png", "tiff"},
		{text, "text/plain", "notes.TXT", "txt"},
		{text, "", "archive.tar.gz", "gz"},
		{text, "image/svg+xml", "logo.svg", "svg"},
		{text, "", "noext", "bin"},
		{text, "", "weird.ex t", "bin"},
		{text, "", "evil.../x", "bin"},
		{text, "", "long.abcdefghij", "bin"},
		{nil, "", "", "bin"},
	}
	for _, c := range cases {
		if got := mediaExt(c.data, c.mime, c.name); got != c.want {
			t.Errorf("mediaExt(%.12q, %q, %q) = %q, want %q", c.data, c.mime, c.name, got, c.want)
		}
	}
}

// Attachments expire with the content files, and one that keeps being
// resent stays: retaining refreshes it.
func TestMediaExpiresWithContentUnlessRetained(t *testing.T) {
	start := time.Now()
	clock := start
	content := 24 * time.Hour
	l, root := openForMedia(t, func() time.Time { return clock }, content)

	old, kept := []byte("old attachment"), []byte("resent attachment")
	oldDigest, keptDigest := MediaDigest(old), MediaDigest(kept)
	for digest, data := range map[string][]byte{oldDigest: old, keptDigest: kept} {
		if err := l.StoreMedia(digest, "image/png", "", data); err != nil {
			t.Fatal(err)
		}
	}
	// A write that never finished leaves a temporary file behind.
	stray := filepath.Join(root, mediaDir, oldDigest[:2], mediaTempPrefix+oldDigest+"-123")
	if err := os.WriteFile(stray, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}

	// All three were last written 20 hours ago; the content retention is 24.
	written := start.Add(-20 * time.Hour)
	oldPath, _, _ := l.MediaPath(oldDigest)
	keptPath, _, _ := l.MediaPath(keptDigest)
	for _, path := range []string{oldPath, keptPath, stray} {
		if err := os.Chtimes(path, written, written); err != nil {
			t.Fatal(err)
		}
	}

	// Six hours on they are all past it, but a request has resent one.
	clock = start.Add(6 * time.Hour)
	if !l.RetainMedia(keptDigest) {
		t.Fatal("retain must find the stored attachment")
	}
	(&writer{l: l}).removeExpired()

	if _, _, err := l.MediaPath(oldDigest); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the expired attachment must be gone: %v", err)
	}
	if _, err := os.Stat(stray); err == nil {
		t.Fatal("an unfinished write must be cleaned up")
	}
	if _, _, err := l.MediaPath(keptDigest); err != nil {
		t.Fatalf("the retained attachment must stay: %v", err)
	}
}

// With no content retention, attachments follow the session retention.
func TestMediaFollowsSessionRetentionWhenContentHasNone(t *testing.T) {
	start := time.Now()
	clock := start
	root := t.TempDir()
	l, err := open(root, 48*time.Hour, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	data := []byte("attachment")
	digest := MediaDigest(data)
	if err := l.StoreMedia(digest, "image/png", "", data); err != nil {
		t.Fatal(err)
	}
	path, _, _ := l.MediaPath(digest)
	old := start.Add(-72 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	(&writer{l: l}).removeExpired()
	if _, _, err := l.MediaPath(digest); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an attachment past the session retention must expire: %v", err)
	}
}
