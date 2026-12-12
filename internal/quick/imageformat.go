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

	"quick2api/internal/chat"
)

// maxConvertedImagePixels bounds the decoded size of an image re-encoded for
// upload: a few hundred bytes of WebP or GIF can declare a 16k×16k canvas,
// and decoding allocates width×height×4 bytes up front.
const maxConvertedImagePixels = 25_000_000

// imageTypes are the picture types a caller can send: Quick takes PNG and
// JPEG, and the others are converted to PNG on the way (uploadableImage).
const imageTypes = "PNG, JPEG, GIF, WebP, BMP or TIFF"

// uploadableImage returns the image in a type Quick's upload-attachment
// accepts. That endpoint takes only image/png and image/jpeg and rejects every
// other image type with a 400, so WebP, GIF (first frame), BMP and TIFF are
// re-encoded as PNG.
func uploadableImage(data []byte, mimeType string) ([]byte, string, error) {
	media, err := imageHeader(data, mimeType)
	if err != nil {
		return nil, "", err
	}
	if media == "image/png" || media == "image/jpeg" {
		return data, media, checkDecodable(data, media)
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

// imageHeader reads an image's header and returns the type it goes up as: the
// type its bytes are when this package reads them, whatever the caller
// declared, else the declared type, sniffed from the bytes when empty or
// generic. It reads the dimensions and never the pixels, so it costs next to
// nothing. It fails for what the header shows: bytes that are no picture this
// package reads, a PNG or JPEG whose header is broken, and a picture of
// another type too large to convert. A PNG or JPEG cut off after its header
// passes; only decoding all of it finds that (checkDecodable).
func imageHeader(data []byte, mimeType string) (string, error) {
	declared := mediaType(mimeType)
	if declared == "" || declared == "application/octet-stream" {
		declared = mediaType(http.DetectContentType(data))
	}
	if declared == "image/jpg" {
		declared = "image/jpeg"
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		if declared != "image/png" && declared != "image/jpeg" {
			return "", fmt.Errorf("unsupported image type %s (send %s)", declared, imageTypes)
		}
		if unsupportedFeature(err) {
			return declared, nil
		}
		return "", fmt.Errorf("the %s image is corrupt or truncated: %v", declared, err)
	}
	media := "image/" + format
	if media == "image/png" || media == "image/jpeg" {
		return media, nil
	}
	if pixels := int64(config.Width) * int64(config.Height); pixels > maxConvertedImagePixels {
		return "", fmt.Errorf("%s image of %dx%d is too large to convert to PNG", media, config.Width, config.Height)
	}
	return media, nil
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
	if err == nil || unsupportedFeature(err) {
		return nil
	}
	return fmt.Errorf("the %s image is corrupt or truncated: %v", media, err)
}

// unsupportedFeature reports a PNG or JPEG that uses something Go's decoders
// do not read, which says nothing about whether Quick can.
func unsupportedFeature(err error) bool {
	var pngUnsupported png.UnsupportedError
	var jpegUnsupported jpeg.UnsupportedError
	return errors.As(err, &pngUnsupported) || errors.As(err, &jpegUnsupported)
}

// CheckAttachments returns why each attachment of the request's turn would be
// refused, numbered as the turn carries them, when the request alone shows
// that none of them can reach Quick: each is an image whose type or header
// fails (imageHeader). It returns nil while any of them may still go through:
// a URL, which only its download tells; a document, which Quick's own list of
// types judges; a PNG or JPEG cut off past its header, which only a full
// decode finds (uploadImages refuses those). A turn that answers tool calls is
// never refused for its attachments: it tells the model which ones it could
// not send (toolResults).
func CheckAttachments(req chat.Request) []string {
	if len(req.Images) == 0 {
		return nil
	}
	// Normalization merges the trailing user messages into the one the turn
	// sends; the tool results may be in any of them.
	for i := len(req.Messages) - 1; i >= 0 && req.Messages[i].Role == "user"; i-- {
		for _, block := range req.Messages[i].Blocks {
			if block.Type == "tool_result" {
				return nil
			}
		}
	}
	reasons := make([]string, 0, len(req.Images))
	for i, attachment := range req.Images {
		if attachment.File || len(attachment.Data) == 0 {
			return nil
		}
		_, err := imageHeader(attachment.Data, attachment.MimeType)
		if err == nil {
			return nil
		}
		reasons = append(reasons, fmt.Sprintf("attachment %d: %v", i+1, err))
	}
	return reasons
}

// mediaType lowercases a MIME type and drops its parameters.
func mediaType(mimeType string) string {
	return strings.ToLower(strings.TrimSpace(strings.SplitN(mimeType, ";", 2)[0]))
}
