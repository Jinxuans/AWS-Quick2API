package convlog

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Images and files a request carried are kept next to the content files,
// under media/<first two digest chars>/<sha256>.<ext>. A file is named by the
// digest of its bytes, so the same attachment sent again, in the same or
// another session, is stored once. The extension only says how to serve it.
//
// Media follow the content retention: a file expires after that long without
// being written or retained, so an attachment a session keeps resending stays
// as long as the session does.
const (
	mediaDir = "media"
	// MaxMediaBytes caps one stored attachment. A larger one is recorded
	// without its bytes.
	MaxMediaBytes = 32 << 20
	// mediaTouchEvery spares the file system a timestamp update on every
	// request that resends an attachment.
	mediaTouchEvery = time.Hour
	mediaTempPrefix = ".tmp-"
)

// ErrMediaTooLarge is an attachment above MaxMediaBytes.
var ErrMediaTooLarge = errors.New("attachment is larger than the media store keeps")

// ErrBadMediaDigest is a digest that is not a lowercase hex sha256.
var ErrBadMediaDigest = errors.New("media digest must be a lowercase hex sha256")

// MediaDigest names data in the media store.
func MediaDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ValidMediaDigest reports whether s can name a stored file. It is the only
// form that reaches the file system: a digest never carries a path.
func ValidMediaDigest(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// pictureExt names the pictures the console shows in place, by what
// http.DetectContentType finds in their bytes.
var pictureExt = map[string]string{
	"image/png":  "png",
	"image/jpeg": "jpg",
	"image/gif":  "gif",
	"image/webp": "webp",
}

// sniffedExt names the other types http.DetectContentType finds, for a file
// whose name has no usable extension.
var sniffedExt = map[string]string{
	"image/bmp":          "bmp",
	"application/pdf":    "pdf",
	"audio/wave":         "wav",
	"audio/mpeg":         "mp3",
	"application/ogg":    "ogg",
	"video/mp4":          "mp4",
	"video/webm":         "webm",
	"application/zip":    "zip",
	"application/x-gzip": "gz",
}

// declaredExt names the declared types a file is named by when neither its
// name nor its bytes say what it is.
var declaredExt = map[string]string{
	"application/pdf": "pdf",
	"image/tiff":      "tiff",
}

// mediaExt is how a stored file is named and later served. Only the bytes
// make it a picture the console shows in place: a WAV a client sent as an
// image named image-1.png is stored as the WAV it is and offered as a
// download, not shown as a broken picture. Any other file takes the original
// file's extension (so a .docx is not called a zip), else the type its bytes
// are, else its declared type, else "bin".
func mediaExt(data []byte, mime, name string) string {
	sniffed := baseMediaType(http.DetectContentType(data))
	if ext, ok := pictureExt[sniffed]; ok {
		return ext
	}
	if ext := nameExt(name); ext != "" {
		return ext
	}
	if ext, ok := sniffedExt[sniffed]; ok {
		return ext
	}
	if ext, ok := declaredExt[baseMediaType(mime)]; ok {
		return ext
	}
	return "bin"
}

// nameExt is a file name's extension when it can name a stored file: short,
// plain, and not a picture's, which only the bytes decide.
func nameExt(name string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	if len(ext) == 0 || len(ext) > 8 {
		return ""
	}
	for i := 0; i < len(ext); i++ {
		c := ext[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return ""
		}
	}
	switch ext {
	case "png", "jpg", "jpeg", "gif", "webp":
		return ""
	}
	return ext
}

func baseMediaType(mime string) string {
	base := strings.ToLower(strings.TrimSpace(mime))
	if i := strings.IndexByte(base, ';'); i >= 0 {
		base = strings.TrimSpace(base[:i])
	}
	return base
}

func (l *Logger) mediaDirFor(digest string) string {
	return filepath.Join(l.root, mediaDir, digest[:2])
}

// MediaPath finds the stored file for digest and returns its path and
// extension. ErrNotFound means it was never stored or has expired.
func (l *Logger) MediaPath(digest string) (path, ext string, err error) {
	if l == nil {
		return "", "", ErrNotFound
	}
	if !ValidMediaDigest(digest) {
		return "", "", ErrBadMediaDigest
	}
	entries, err := os.ReadDir(l.mediaDirFor(digest))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", "", ErrNotFound
		}
		return "", "", err
	}
	prefix := digest + "."
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasPrefix(name, prefix) {
			return filepath.Join(l.mediaDirFor(digest), name), strings.TrimPrefix(name, prefix), nil
		}
	}
	return "", "", ErrNotFound
}

// StoreMedia keeps data under digest. Bytes already stored are left alone and
// only kept from expiring. The bytes, mime and name decide how the file is
// named (mediaExt); the bytes are written whole or not at all.
func (l *Logger) StoreMedia(digest, mime, name string, data []byte) error {
	if l == nil {
		return nil
	}
	if !ValidMediaDigest(digest) {
		return ErrBadMediaDigest
	}
	if len(data) > MaxMediaBytes {
		return ErrMediaTooLarge
	}
	if path, _, err := l.MediaPath(digest); err == nil {
		l.touchMedia(path)
		return nil
	}
	dir := l.mediaDirFor(digest)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, mediaTempPrefix+digest+"-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	final := filepath.Join(dir, digest+"."+mediaExt(data, mime, name))
	if err := os.Rename(tmp.Name(), final); err != nil {
		_ = os.Remove(tmp.Name())
		// A concurrent request storing the same bytes won the race.
		if _, _, found := l.MediaPath(digest); found == nil {
			return nil
		}
		return err
	}
	return nil
}

// RetainMedia reports whether digest is stored, and keeps it from expiring.
func (l *Logger) RetainMedia(digest string) bool {
	path, _, err := l.MediaPath(digest)
	if err != nil {
		return false
	}
	l.touchMedia(path)
	return true
}

func (l *Logger) touchMedia(path string) {
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	now := l.now()
	if now.Sub(info.ModTime()) > mediaTouchEvery {
		_ = os.Chtimes(path, now, now)
	}
}

// StoreMedia keeps an attachment of this request's content; see Logger.StoreMedia.
func (t *Turn) StoreMedia(digest, mime, name string, data []byte) error {
	if t == nil {
		return nil
	}
	return t.l.StoreMedia(digest, mime, name, data)
}

// RetainMedia reports whether an attachment an earlier request stored is still
// there, and keeps it from expiring.
func (t *Turn) RetainMedia(digest string) bool {
	return t != nil && t.l.RetainMedia(digest)
}

// removeExpiredMedia deletes stored attachments, and the temporary files of
// writes that never finished, last touched before cutoff.
func (w *writer) removeExpiredMedia(cutoff time.Time) {
	if cutoff.IsZero() {
		return
	}
	root := filepath.Join(w.l.root, mediaDir)
	var dirs []string
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(path)
		}
		return nil
	})
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, dir := range dirs {
		if dir != root {
			_ = os.Remove(dir) // fails, harmlessly, unless empty
		}
	}
}
