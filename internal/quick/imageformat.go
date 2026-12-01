package quick

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // registers the GIF decoder for image.Decode
	"image/jpeg"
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
		return data, media, checkDecodable(data, media)
	case "image/jpeg", "image/jpg":
		return data, "image/jpeg", checkDecodable(data, "image/jpeg")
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

// checkDecodable rejects a PNG or JPEG that is cut off or corrupt. Quick takes
// the upload and then either answers as if no image had come (a bad header) or
// fails the whole turn with a 502 (a truncated body), neither of which tells
// the caller the image was the problem. A feature Go's decoders do not support,
// and an image too large to decode here, are Quick's to judge.
func checkDecodable(data []byte, media string) error {
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err == nil && int64(config.Width)*int64(config.Height) <= maxConvertedImagePixels {
		_, _, err = image.Decode(bytes.NewReader(data))
	}
	var pngUnsupported png.UnsupportedError
	var jpegUnsupported jpeg.UnsupportedError
	if err == nil || errors.As(err, &pngUnsupported) || errors.As(err, &jpegUnsupported) {
		return nil
	}
	return fmt.Errorf("the %s image is corrupt or truncated: %v", media, err)
}

// mediaType lowercases a MIME type and drops its parameters.
func mediaType(mimeType string) string {
	return strings.ToLower(strings.TrimSpace(strings.SplitN(mimeType, ";", 2)[0]))
}
