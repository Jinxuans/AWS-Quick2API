package prompt

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"quick2api/internal/chat"
)

// ExtractMessageContent extracts text and images from an OpenAI message
// content value. Both the plain-string and the content-part forms are
// accepted, including Anthropic-style base64 image sources. An image part it
// cannot read fails with chat.ErrUnreadableImage.
func ExtractMessageContent(raw json.RawMessage) (string, []chat.Image, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text, nil, nil
	}
	var parts []contentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return strings.TrimSpace(string(raw)), nil, nil
	}
	var texts []string
	var images []chat.Image
	for _, part := range parts {
		url := ""
		switch part.Type {
		case "text", "input_text", "output_text":
			if part.Text != "" {
				texts = append(texts, part.Text)
			}
			continue
		case "image_url", "input_image":
			url = extractImageURL(part.ImageURL, part.URL)
		case "file", "input_file":
			file, ok := filePart(part, len(images))
			if !ok {
				return "", nil, chat.ErrUnreadableFile
			}
			images = append(images, file)
			continue
		case "image":
			switch {
			case part.Source == nil:
			case strings.EqualFold(part.Source.Type, "base64") && part.Source.Data != "":
				mimeType := strings.TrimSpace(part.Source.MediaType)
				if mimeType == "" {
					mimeType = "image/png"
				}
				url = "data:" + mimeType + ";base64," + part.Source.Data
			default:
				url = strings.TrimSpace(part.Source.URL)
			}
		default:
			continue
		}
		image, ok := imageFromURL(url, len(images))
		if !ok {
			return "", nil, chat.ErrUnreadableImage
		}
		images = append(images, image)
	}
	return strings.Join(texts, "\n"), images, nil
}

// fileFields are the fields of a file part: file_data is a data URL or bare
// base64, file_url an http(s) URL, file_id a reference to a file uploaded to
// OpenAI, which this gateway cannot resolve.
type fileFields struct {
	FileData string `json:"file_data,omitempty"`
	FileURL  string `json:"file_url,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	Filename string `json:"filename,omitempty"`
}

func filePart(part contentPart, index int) (chat.Image, bool) {
	fields := part.fileFields
	if part.File != nil {
		fields = *part.File
	}
	switch {
	case fields.FileData != "":
		return chat.FileFromData(index+1, fields.Filename, fields.FileData)
	case fields.FileURL != "":
		return chat.FileFromURL(index+1, fields.Filename, fields.FileURL)
	}
	return chat.Image{}, false
}

type contentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	URL      string          `json:"url,omitempty"`
	ImageURL json.RawMessage `json:"image_url,omitempty"`
	File     *fileFields     `json:"file,omitempty"`
	fileFields
	Source *struct {
		Type      string `json:"type,omitempty"`
		MediaType string `json:"media_type,omitempty"`
		Data      string `json:"data,omitempty"`
		URL       string `json:"url,omitempty"`
	} `json:"source,omitempty"`
}

func extractImageURL(raw json.RawMessage, fallback string) string {
	if len(raw) > 0 && string(raw) != "null" {
		var value string
		if err := json.Unmarshal(raw, &value); err == nil && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
		var object struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(raw, &object); err == nil && strings.TrimSpace(object.URL) != "" {
			return strings.TrimSpace(object.URL)
		}
	}
	return strings.TrimSpace(fallback)
}

func imageFromURL(rawURL string, index int) (chat.Image, bool) {
	if strings.HasPrefix(rawURL, "data:") {
		comma := strings.IndexByte(rawURL, ',')
		if comma < 0 {
			return chat.Image{}, false
		}
		meta := rawURL[5:comma]
		payload := rawURL[comma+1:]
		mimeType := "image/png"
		if semi := strings.IndexByte(meta, ';'); semi > 0 {
			mimeType = meta[:semi]
		} else if meta != "" && !strings.Contains(meta, "base64") {
			mimeType = meta
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(payload))
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(strings.TrimSpace(payload))
			if err != nil {
				return chat.Image{}, false
			}
		}
		extension := "png"
		switch strings.ToLower(mimeType) {
		case "image/jpeg", "image/jpg":
			extension = "jpg"
		case "image/webp":
			extension = "webp"
		case "image/gif":
			extension = "gif"
		}
		return chat.Image{
			Name:     fmt.Sprintf("image-%d.%s", index+1, extension),
			MimeType: mimeType,
			Data:     decoded,
		}, true
	}
	if strings.HasPrefix(rawURL, "http://") || strings.HasPrefix(rawURL, "https://") {
		return chat.Image{Name: fmt.Sprintf("image-%d.png", index+1), URL: rawURL}, true
	}
	return chat.Image{}, false
}
