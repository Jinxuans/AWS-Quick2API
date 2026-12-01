package chat

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"unicode/utf8"
)

// ErrUnreadableFile is a message file that carries neither base64 data nor an
// http(s) URL (a bare file_id, for one). The request fails with it: a reply
// that never saw the file would answer a different question.
var ErrUnreadableFile = errors.New("a file in the messages is neither valid base64 file data nor an http(s) URL; uploaded file ids are not supported")

// FileExtensions maps the document types Quick's upload-attachment accepts
// and a client is likely to send to the extension that names them.
var FileExtensions = map[string]string{
	"application/pdf":  ".pdf",
	"text/plain":       ".txt",
	"text/markdown":    ".md",
	"text/csv":         ".csv",
	"application/json": ".json",
	"text/html":        ".html",
	"text/xml":         ".xml",
	"application/yaml": ".yaml",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   ".docx",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         ".xlsx",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx",
}

// FileMimeFromName guesses a document's type from its extension.
func FileMimeFromName(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if ext == ".yml" {
		ext = ".yaml"
	}
	for mimeType, known := range FileExtensions {
		if known == ext {
			return mimeType
		}
	}
	return ""
}

// NewFile builds the attachment for a document a client sent. The declared
// type wins over the file name's extension, which wins over sniffing; bytes
// that are none of those stay application/octet-stream and Quick decides.
func NewFile(index int, name, mimeType string, data []byte, rawURL string) Image {
	mimeType = strings.ToLower(strings.TrimSpace(strings.SplitN(mimeType, ";", 2)[0]))
	if mimeType == "" || mimeType == "application/octet-stream" {
		mimeType = FileMimeFromName(name)
	}
	if mimeType == "" && len(data) > 0 {
		switch sniffed := strings.SplitN(http.DetectContentType(data), ";", 2)[0]; {
		case sniffed == "application/pdf":
			mimeType = sniffed
		case sniffed == "text/plain" && utf8.Valid(data):
			mimeType = sniffed
		}
	}
	ext := FileExtensions[mimeType]
	name = path.Base(strings.ReplaceAll(strings.TrimSpace(name), `\`, "/"))
	if name == "." || name == "/" || name == "" {
		name = fmt.Sprintf("file-%d%s", index, ext)
	} else if ext != "" && !strings.EqualFold(path.Ext(name), ext) {
		name += ext
	}
	return Image{Name: name, MimeType: mimeType, Data: data, URL: rawURL, File: true}
}

// FileFromData reads a file_data value: a data URL, or bare base64 whose type
// then comes from the name or the bytes.
func FileFromData(index int, name, fileData string) (Image, bool) {
	fileData = strings.TrimSpace(fileData)
	mimeType := ""
	if strings.HasPrefix(fileData, "data:") {
		comma := strings.IndexByte(fileData, ',')
		if comma < 0 {
			return Image{}, false
		}
		mimeType, _, _ = strings.Cut(fileData[5:comma], ";")
		fileData = fileData[comma+1:]
	}
	data, err := base64.StdEncoding.DecodeString(fileData)
	if err != nil {
		if data, err = base64.RawStdEncoding.DecodeString(fileData); err != nil {
			return Image{}, false
		}
	}
	if len(data) == 0 {
		return Image{}, false
	}
	return NewFile(index, name, mimeType, data, ""), true
}

// FileFromURL builds a file to download from an http(s) URL.
func FileFromURL(index int, name, rawURL string) (Image, bool) {
	rawURL = strings.TrimSpace(rawURL)
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return Image{}, false
	}
	if strings.TrimSpace(name) == "" {
		name = path.Base(strings.SplitN(strings.SplitN(rawURL, "?", 2)[0], "#", 2)[0])
	}
	return NewFile(index, name, "", nil, rawURL), true
}
