package quick

import (
	"bytes"
	"fmt"
	"image"
	_ "image/gif" // registers the GIF decoder for image.Decode
	"image/png"
	"net/http"
	"strings"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// maxConvertedImagePixels bounds the decoded size of an image re-encoded for
// upload: a few hundred bytes of WebP or GIF can declare a 16k×16k canvas,
// and decoding allocates width×height×4 bytes up front.
const maxConvertedImagePixels = 25_000_000

// uploadableImage returns the image in a type Quick's upload-attachment
// accepts. That endpoint takes only image/png and image/jpeg and rejects every
// other image type with a 400, so WebP, GIF (first frame), BMP and TIFF are
// re-encoded as PNG. An empty or generic type is sniffed from the bytes.
func uploadableImage(data []byte, mimeType string) ([]byte, string, error) {
	media := mediaType(mimeType)
	if media == "" || media == "application/octet-stream" {
		media = mediaType(http.DetectContentType(data))
	}
	switch media {
	case "image/png":
		return data, media, nil
	case "image/jpeg", "image/jpg":
		return data, "image/jpeg", nil
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("unsupported image type %s: Quick accepts PNG and JPEG", media)
	}
	if pixels := int64(config.Width) * int64(config.Height); pixels > maxConvertedImagePixels {
		return nil, "", fmt.Errorf("%s image of %dx%d is too large to convert to PNG", media, config.Width, config.Height)
	}
	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("decode %s image: %w", media, err)
	}
	var out bytes.Buffer
	if err := png.Encode(&out, decoded); err != nil {
		return nil, "", fmt.Errorf("encode %s image as PNG: %w", media, err)
	}
	return out.Bytes(), "image/png", nil
}

// mediaType lowercases a MIME type and drops its parameters.
func mediaType(mimeType string) string {
	return strings.ToLower(strings.TrimSpace(strings.SplitN(mimeType, ";", 2)[0]))
}
