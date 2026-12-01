package quick

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
)

func testPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for x := 0; x < 64; x++ {
		for y := 0; y < 64; y++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 4), G: uint8(y * 4), B: 90, A: 255})
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// noisePNG is a valid PNG of at least size bytes: noise does not compress.
func noisePNG(t *testing.T, size int) []byte {
	t.Helper()
	random := rand.New(rand.NewSource(1))
	for side := 128; ; side *= 2 {
		img := image.NewNRGBA(image.Rect(0, 0, side, side))
		random.Read(img.Pix)
		var out bytes.Buffer
		if err := png.Encode(&out, img); err != nil {
			t.Fatal(err)
		}
		if out.Len() >= size {
			return out.Bytes()
		}
	}
}

func TestCheckDecodableRejectsCorruptAndTruncatedImages(t *testing.T) {
	good := testPNG(t)
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		data  []byte
		media string
		ok    bool
	}{
		"valid png":      {good, "image/png", true},
		"valid jpeg":     {jpg.Bytes(), "image/jpeg", true},
		"truncated png":  {good[:len(good)/2], "image/png", false},
		"truncated jpeg": {jpg.Bytes()[:jpg.Len()/2], "image/jpeg", false},
		"bad header":     {append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("garbage"), 20)...), "image/png", false},
		"text as png":    {[]byte("this is not an image"), "image/png", false},
	} {
		_, _, err := uploadableImage(c.data, c.media)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", name, err, c.ok)
		}
	}
}

type fakeUpload struct {
	mu    sync.Mutex
	names []string
	types []string
}

// quickUploadServer accepts PNG, JPEG, PDF and text like Quick's
// upload-attachment, refuses every other contentType with the 400 Quick sends,
// and fails every upload with a 500 when broken is set.
func quickUploadServer(t *testing.T, broken bool) (*httptest.Server, *fakeUpload) {
	t.Helper()
	seen := &fakeUpload{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/integration/quick-work/upload-attachment":
			if broken {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"boom"}`))
				return
			}
			contentType := r.URL.Query().Get("contentType")
			switch contentType {
			case "image/png", "image/jpeg", "application/pdf", "text/plain":
			default:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"1 validation error detected: Value at 'contentType' failed to satisfy constraint: Member must satisfy enum value set: [image/png]"}`))
				return
			}
			seen.mu.Lock()
			seen.names = append(seen.names, r.URL.Query().Get("name"))
			seen.types = append(seen.types, contentType)
			seen.mu.Unlock()
			_, _ = w.Write([]byte(`{"attachmentId":"att-1"}`))
		case "/integration/quick-work/attachment-dlp-status":
			_, _ = w.Write([]byte(`{"dlpJobStatus":"COMPLETED","policyAction":"ALLOW"}`))
		case "/integration/quick-work/qbs-event":
			inner, _ := json.Marshal(map[string]any{"path": "/data/attached_files/x"})
			apiResp, _ := json.Marshal(map[string]any{"type": "api_response", "status": 200, "body": string(inner)})
			_ = json.NewEncoder(w).Encode(map[string]any{"eventResponse": map[string]any{"invokeAgentResponse": string(apiResp)}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, seen
}

func uploadConversation(t *testing.T, srv *httptest.Server) *conversation {
	t.Helper()
	dir := writeAccountFiles(t, `{"accounts":[{"id":"a1","tenant_url":"https://127.0.0.1:1","access_token":"at","access_token_expiry":2000000000}]}`)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(store, "QUICK_WORK_DESKTOP_WINDOWS", true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	return &conversation{mgr: mgr, acct: auth.Account{ID: "a1", TenantURL: srv.URL, AccessToken: "at"}, thread: "tid-1"}
}

func TestUploadImagesFailsTheTurnWhenNothingCouldBeDelivered(t *testing.T) {
	srv, _ := quickUploadServer(t, false)
	c := uploadConversation(t, srv)
	svg := chat.Image{Name: "a.svg", MimeType: "image/svg+xml", Data: []byte("<svg/>")}
	corrupt := chat.Image{Name: "b.png", MimeType: "image/png", Data: []byte("not a png at all")}
	attachments, failed, err := c.uploadImages(context.Background(), []chat.Image{svg, corrupt})
	var invalid *InvalidRequestError
	if !errors.As(err, &invalid) || len(attachments) != 0 || len(failed) != 2 {
		t.Fatalf("attachments=%v failed=%v err=%v, want a 400 for two refused images", attachments, failed, err)
	}
	if !strings.Contains(err.Error(), "a.svg") || !strings.Contains(err.Error(), "b.png") {
		t.Errorf("error should name the images: %v", err)
	}
}

func TestUploadImagesKeepsTheTurnWhenSomeWereDelivered(t *testing.T) {
	srv, _ := quickUploadServer(t, false)
	c := uploadConversation(t, srv)
	good := chat.Image{Name: "ok.png", MimeType: "image/png", Data: testPNG(t)}
	svg := chat.Image{Name: "a.svg", MimeType: "image/svg+xml", Data: []byte("<svg/>")}
	attachments, failed, err := c.uploadImages(context.Background(), []chat.Image{good, svg})
	if err != nil || len(attachments) != 1 || len(failed) != 1 || !strings.HasPrefix(failed[0], "a.svg: ") {
		t.Fatalf("attachments=%v failed=%v err=%v, want one delivered and a.svg reported", attachments, failed, err)
	}
}

func TestUploadImagesServiceFailureIsNotTheCallersFault(t *testing.T) {
	srv, _ := quickUploadServer(t, true)
	c := uploadConversation(t, srv)
	_, _, err := c.uploadImages(context.Background(), []chat.Image{{Name: "ok.png", MimeType: "image/png", Data: testPNG(t)}})
	var invalid *InvalidRequestError
	if err == nil || errors.As(err, &invalid) {
		t.Fatalf("err = %v, want a service error that is not a 400", err)
	}
}

func TestUploadImagesSendsDocumentsUnconverted(t *testing.T) {
	srv, seen := quickUploadServer(t, false)
	c := uploadConversation(t, srv)
	pdf, _ := chat.FileFromData(1, "report.pdf", "data:application/pdf;base64,JVBERi0xLjQKZmFrZQ==")
	other, _ := chat.FileFromData(2, "report.pdf", "data:application/pdf;base64,JVBERi0xLjQKb3RoZXI=")
	notes, _ := chat.FileFromData(3, "notes.txt", "data:text/plain;base64,aGVsbG8gdG9rZW4K")
	attachments, failed, err := c.uploadImages(context.Background(), []chat.Image{pdf, other, notes})
	if err != nil || len(failed) != 0 || len(attachments) != 3 {
		t.Fatalf("attachments=%v failed=%v err=%v", attachments, failed, err)
	}
	if strings.Join(seen.types, ",") != "application/pdf,application/pdf,text/plain" {
		t.Errorf("types = %v", seen.types)
	}
	if seen.names[0] != "report.pdf" || seen.names[1] == "report.pdf" || !strings.HasSuffix(seen.names[1], "-report.pdf") || seen.names[2] != "notes.txt" {
		t.Errorf("names = %v, want same-named files kept apart", seen.names)
	}
}
