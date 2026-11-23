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
// accepted, including Anthropic-style base64 image sources.
func ExtractMessageContent(raw json.RawMessage) (string, []chat.Image) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text, nil
	}
	var parts []contentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return strings.TrimSpace(string(raw)), nil
	}
	var texts []string
	var images []chat.Image
	for _, part := range parts {
		switch part.Type {
		case "text", "input_text", "output_text":
			if part.Text != "" {
				texts = append(texts, part.Text)
			}
		case "image_url", "input_image":
			if url := extractImageURL(part.ImageURL, part.URL); url != "" {
				if image, ok := imageFromURL(url, len(images)); ok {
					images = append(images, image)
				}
			}
		case "image":
			if part.Source == nil {
				continue
			}
			if strings.EqualFold(part.Source.Type, "base64") && part.Source.Data != "" {
				mimeType := strings.TrimSpace(part.Source.MediaType)
				if mimeType == "" {
					mimeType = "image/png"
				}
				if image, ok := imageFromURL("data:"+mimeType+";base64,"+part.Source.Data, len(images)); ok {
					images = append(images, image)
				}
			} else if url := strings.TrimSpace(part.Source.URL); url != "" {
				if image, ok := imageFromURL(url, len(images)); ok {
					images = append(images, image)
				}
			}
		}
	}
	return strings.Join(texts, "\n"), images
}

type contentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	URL      string          `json:"url,omitempty"`
	ImageURL json.RawMessage `json:"image_url,omitempty"`
	Source   *struct {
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
