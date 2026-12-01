package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/config"
	"quick2api/internal/convlog"
)

// testPNG is a real picture whose colour makes its bytes unique.
func testPNG(t *testing.T, shade uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for x := 0; x < 4; x++ {
		for y := 0; y < 4; y++ {
			img.Set(x, y, color.RGBA{R: shade, G: 90, B: 200, A: 255})
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func dataURL(mime string, data []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// mediaContent is the part of a content block these tests read.
type mediaContent struct {
	Messages []struct {
		Role   string `json:"role"`
		Blocks []struct {
			Type  string `json:"type"`
			Text  string `json:"text"`
			Media []struct {
				Kind   string `json:"kind"`
				Name   string `json:"name"`
				Mime   string `json:"mime"`
				Size   int    `json:"size"`
				Digest string `json:"digest"`
				Stored bool   `json:"stored"`
				URL    string `json:"url"`
				Note   string `json:"note"`
			} `json:"media"`
		} `json:"blocks"`
	} `json:"messages"`
}

func fetchMediaContent(t *testing.T, srv *Server, id string, cookie *http.Cookie) mediaContent {
	t.Helper()
	code, _, raw := getContent(t, srv, id, cookie)
	if code != http.StatusOK {
		t.Fatalf("content for %s: %d %s", id, code, raw)
	}
	var content mediaContent
	if err := json.Unmarshal([]byte(raw), &content); err != nil {
		t.Fatal(err)
	}
	return content
}

func getMedia(srv *Server, query string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/admin/requests/media?"+query, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	} else {
		req.Header.Set("Authorization", "Bearer "+srv.conf().APIKeys[0])
	}
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)
	return recorder
}

func answerOK(stub *gatewayStub) {
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "seen") }
}

// With content logging on, the images and files a request carried are stored
// with it and an administrator can read them back byte for byte: a picture is
// shown in place, any other file is only ever a download.
func TestRequestContentRecordsImagesAndFiles(t *testing.T) {
	stub, srv, requestLog, logDir := newContentServer(t, config.ContentAll)
	cookie := adminCookie(t, srv)
	answerOK(stub)

	picture := testPNG(t, 10)
	pdf := []byte("%PDF-1.4\nnot really a pdf\n")
	page := []byte("<html><script>alert(document.cookie)</script></html>")
	vector := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	user, _ := json.Marshal([]map[string]any{
		{"type": "text", "text": "what are these?"},
		{"type": "image_url", "image_url": map[string]string{"url": dataURL("image/png", picture)}},
		{"type": "file", "file": map[string]string{"filename": "notes/report.pdf", "file_data": dataURL("application/pdf", pdf)}},
		{"type": "file", "file": map[string]string{"filename": "page.html", "file_data": dataURL("text/html", page)}},
		{"type": "file", "file": map[string]string{"filename": "logo.svg", "file_data": dataURL("image/svg+xml", vector)}},
	})
	response := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":`+string(user)+`}]}`)
	if response.Code != http.StatusOK {
		t.Fatalf("request failed: %d %s", response.Code, response.Body.String())
	}
	id := response.Header().Get("X-Request-Id")

	content := fetchMediaContent(t, srv, id, cookie)
	blocks := content.Messages[0].Blocks
	if len(blocks) != 5 || blocks[0].Type != "text" {
		t.Fatalf("expected the text and four attachments: %+v", blocks)
	}
	want := []struct {
		kind, name, mime string
		data             []byte
	}{
		{"image", "", "image/png", picture},
		{"file", "report.pdf", "application/pdf", pdf},
		{"file", "page.html", "text/html", page},
		{"file", "logo.svg", "image/svg+xml", vector},
	}
	for i, w := range want {
		block := blocks[i+1]
		if block.Type != "image" || len(block.Media) != 1 {
			t.Fatalf("attachment %d is not one media block: %+v", i, block)
		}
		media := block.Media[0]
		if media.Kind != w.kind || media.Mime != w.mime || media.Size != len(w.data) ||
			media.Digest != convlog.MediaDigest(w.data) || !media.Stored || media.Note != "" {
			t.Fatalf("attachment %d: %+v, want kind %s mime %s size %d", i, media, w.kind, w.mime, len(w.data))
		}
		if w.name != "" && media.Name != w.name {
			t.Fatalf("attachment %d name = %q, want %q", i, media.Name, w.name)
		}
		got := getMedia(srv, "digest="+media.Digest+"&name="+w.name, cookie)
		if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), w.data) {
			t.Fatalf("attachment %d: %d, %d bytes back, want %d", i, got.Code, got.Body.Len(), len(w.data))
		}
		header := got.Header()
		if header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(header.Get("Content-Security-Policy"), "sandbox") {
			t.Fatalf("attachment %d must be served locked down: %v", i, header)
		}
		if w.mime == "image/png" {
			if header.Get("Content-Type") != "image/png" || header.Get("Content-Disposition") != "inline" {
				t.Fatalf("a picture is shown in place: %v", header)
			}
			continue
		}
		// Documents, pages and vector images never run as themselves.
		if header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(header.Get("Content-Disposition"), "attachment") {
			t.Fatalf("attachment %d (%s) must download, got %v", i, w.mime, header)
		}
	}
	if disposition := getMedia(srv, "digest="+convlog.MediaDigest(pdf)+"&name=../../etc/report.pdf", cookie).Header().Get("Content-Disposition"); !strings.Contains(disposition, `filename=report.pdf`) {
		t.Fatalf("a download keeps only the file's own name: %q", disposition)
	}

	requestLog.Flush()
	if files := contentFiles(t, logDir); len(files) != 1 {
		t.Fatalf("expected one content file, got %v", files)
	} else if disk, _ := os.ReadFile(files[0]); bytes.Contains(disk, picture) || strings.Contains(string(disk), base64.StdEncoding.EncodeToString(picture)) {
		t.Fatal("attachment bytes belong in the media store, not in the content file")
	}
}

// Only a signed-in administrator reads an attachment, and only by a real digest.
func TestRequestMediaEndpointGuards(t *testing.T) {
	stub, srv, _, _ := newContentServer(t, config.ContentAll)
	cookie := adminCookie(t, srv)
	answerOK(stub)
	picture := testPNG(t, 20)
	user, _ := json.Marshal([]map[string]any{
		{"type": "text", "text": "look"},
		{"type": "image_url", "image_url": map[string]string{"url": dataURL("image/png", picture)}},
	})
	if r := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":`+string(user)+`}]}`); r.Code != http.StatusOK {
		t.Fatalf("request failed: %d %s", r.Code, r.Body.String())
	}
	digest := convlog.MediaDigest(picture)

	if r := getMedia(srv, "digest="+digest, nil); r.Code != http.StatusForbidden || errorCode(r.Body.String()) != "admin_session_required" {
		t.Fatalf("an API key must not read an attachment: %d %s", r.Code, r.Body.String())
	}
	for _, bad := range []string{"", "digest=", "digest=../../config.yaml", "digest=" + strings.ToUpper(digest), "digest=" + digest[:63], "digest=" + digest + "/x"} {
		if r := getMedia(srv, bad, cookie); r.Code != http.StatusBadRequest || errorCode(r.Body.String()) != "invalid_digest" {
			t.Errorf("%q: %d %s, want invalid_digest", bad, r.Code, r.Body.String())
		}
	}
	if r := getMedia(srv, "digest="+convlog.MediaDigest([]byte("never stored")), cookie); r.Code != http.StatusNotFound || errorCode(r.Body.String()) != "media_not_found" {
		t.Fatalf("an unknown digest: %d %s", r.Code, r.Body.String())
	}
	if r := getMedia(srv, "digest="+digest, cookie); r.Code != http.StatusOK {
		t.Fatalf("the stored picture: %d %s", r.Code, r.Body.String())
	}

	srv.conf().RequestLogContent = config.ContentOff
	if r := getMedia(srv, "digest="+digest, cookie); r.Code != http.StatusNotFound || errorCode(r.Body.String()) != "request_log_content_disabled" {
		t.Fatalf("with content logging off nothing is served: %d %s", r.Code, r.Body.String())
	}
}

// A later request that resends an attachment as history, from a new session
// file, finds it stored by the earlier one; one that was never sent whole is
// recorded as not available rather than as a broken picture.
func TestRequestContentHistoryAttachmentsResolveByDigest(t *testing.T) {
	stub, srv, _, _ := newContentServer(t, config.ContentAll)
	cookie := adminCookie(t, srv)
	answerOK(stub)
	seen, unseen := testPNG(t, 30), testPNG(t, 40)

	first, _ := json.Marshal([]map[string]any{
		{"type": "text", "text": "first"},
		{"type": "image_url", "image_url": map[string]string{"url": dataURL("image/png", seen)}},
	})
	if r := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":`+string(first)+`}]}`); r.Code != http.StatusOK {
		t.Fatalf("first request failed: %d %s", r.Code, r.Body.String())
	}

	history := func(image []byte, tail string) string {
		earlier, _ := json.Marshal([]map[string]any{
			{"type": "text", "text": "earlier " + tail},
			{"type": "image_url", "image_url": map[string]string{"url": dataURL("image/png", image)}},
		})
		return `{"model":"quick-opus-5.5","messages":[
			{"role":"user","content":` + string(earlier) + `},
			{"role":"assistant","content":"noted"},
			{"role":"user","content":"and now?"}]}`
	}
	for name, c := range map[string]struct {
		image  []byte
		stored bool
		note   string
	}{
		"stored earlier": {seen, true, ""},
		"never stored":   {unseen, false, "not_available"},
	} {
		r := postAPI(srv, "/v1/chat/completions", history(c.image, name))
		if r.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, r.Code, r.Body.String())
		}
		blocks := fetchMediaContent(t, srv, r.Header().Get("X-Request-Id"), cookie).Messages[0].Blocks
		if len(blocks) != 2 || len(blocks[1].Media) != 1 {
			t.Fatalf("%s: the history image must be listed: %+v", name, blocks)
		}
		media := blocks[1].Media[0]
		if media.Stored != c.stored || media.Note != c.note || media.Digest != convlog.MediaDigest(c.image) {
			t.Fatalf("%s: %+v, want stored=%v note=%q", name, media, c.stored, c.note)
		}
	}
}

// An image a tool returned is recorded with the tool result it belongs to.
func TestRequestContentRecordsToolResultImages(t *testing.T) {
	stub, srv, _, _ := newContentServer(t, config.ContentAll)
	cookie := adminCookie(t, srv)
	answerOK(stub)
	screenshot := testPNG(t, 50)

	response := postAPI(srv, "/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"messages":[
		{"role":"user","content":"screenshot please"},
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"screenshot","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[
			{"type":"text","text":"done"},
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+base64.StdEncoding.EncodeToString(screenshot)+`"}}
		]}]}],
		"tools":[{"name":"screenshot","description":"Take one","input_schema":{"type":"object"}}]}`)
	if response.Code != http.StatusOK {
		t.Fatalf("request failed: %d %s", response.Code, response.Body.String())
	}
	content := fetchMediaContent(t, srv, response.Header().Get("X-Request-Id"), cookie)
	var result *struct {
		media []string
		text  string
	}
	for _, message := range content.Messages {
		for _, block := range message.Blocks {
			if block.Type != "tool_result" {
				continue
			}
			result = &struct {
				media []string
				text  string
			}{text: block.Text}
			for _, media := range block.Media {
				if !media.Stored || media.Mime != "image/png" || media.Size != len(screenshot) {
					t.Fatalf("the tool's image must be stored: %+v", media)
				}
				result.media = append(result.media, media.Digest)
			}
		}
	}
	if result == nil || len(result.media) != 1 || result.media[0] != convlog.MediaDigest(screenshot) || !strings.Contains(result.text, "done") {
		t.Fatalf("the tool result must carry its image: %+v", result)
	}
	if got := getMedia(srv, "digest="+convlog.MediaDigest(screenshot), cookie); got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), screenshot) {
		t.Fatalf("the tool's image must read back: %d", got.Code)
	}
}

// Under "errors" a request that succeeded stores no attachment; one that
// failed keeps its text and its pictures.
func TestRequestContentErrorsModeStoresMediaOnlyForFailures(t *testing.T) {
	stub, srv, requestLog, logDir := newContentServer(t, config.ContentErrors)
	cookie := adminCookie(t, srv)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		if strings.Contains(string(mustJSON(payload)), "please fail") {
			_ = emitGatewayFrame(ws, map[string]any{"type": "rate_limited", "payload": map[string]any{"message": "slow down"}})
			return
		}
		complete(ws, "fine")
	}
	fine, broken := testPNG(t, 60), testPNG(t, 70)
	body := func(text string, picture []byte) string {
		user, _ := json.Marshal([]map[string]any{
			{"type": "text", "text": text},
			{"type": "image_url", "image_url": map[string]string{"url": dataURL("image/png", picture)}},
		})
		return `{"model":"quick-opus-5.5","messages":[{"role":"user","content":` + string(user) + `}]}`
	}
	ok := postAPI(srv, "/v1/chat/completions", body("this one works", fine))
	failed := postAPI(srv, "/v1/chat/completions", body("please fail", broken))
	if ok.Code != http.StatusOK || failed.Code != http.StatusTooManyRequests {
		t.Fatalf("unexpected statuses: %d %s / %d %s", ok.Code, ok.Body.String(), failed.Code, failed.Body.String())
	}
	requestLog.Flush()

	if r := getMedia(srv, "digest="+convlog.MediaDigest(fine), cookie); r.Code != http.StatusNotFound {
		t.Fatalf("a request that succeeded must store no attachment: %d", r.Code)
	}
	blocks := fetchMediaContent(t, srv, failed.Header().Get("X-Request-Id"), cookie).Messages[0].Blocks
	if len(blocks) != 2 || len(blocks[1].Media) != 1 || !blocks[1].Media[0].Stored || blocks[1].Media[0].Digest != convlog.MediaDigest(broken) {
		t.Fatalf("a failed request must keep its picture: %+v", blocks)
	}
	if r := getMedia(srv, "digest="+convlog.MediaDigest(broken), cookie); r.Code != http.StatusOK {
		t.Fatalf("the failed request's picture must read back: %d", r.Code)
	}
	if files, _ := filepath.Glob(filepath.Join(logDir, "media", "*", "*")); len(files) != 1 {
		t.Fatalf("only the failed request's picture is stored, got %v", files)
	}
}

// An attachment above the cap keeps its entry, without bytes, and says why.
func TestRequestContentOversizedAttachmentIsNotStored(t *testing.T) {
	stub, srv, _, logDir := newContentServer(t, config.ContentAll)
	cookie := adminCookie(t, srv)
	answerOK(stub)
	big := bytes.Repeat([]byte("a"), convlog.MaxMediaBytes+1)
	user, _ := json.Marshal([]map[string]any{
		{"type": "text", "text": "this is large"},
		{"type": "file", "file": map[string]string{"filename": "big.txt", "file_data": dataURL("text/plain", big)}},
	})
	response := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":`+string(user)+`}]}`)
	// Whatever the upload makes of it, the content line is already written.
	blocks := fetchMediaContent(t, srv, response.Header().Get("X-Request-Id"), cookie).Messages[0].Blocks
	if len(blocks) != 2 || len(blocks[1].Media) != 1 {
		t.Fatalf("the file must be listed: %+v", blocks)
	}
	media := blocks[1].Media[0]
	if media.Stored || media.Note != "too_large" || media.Size != len(big) || media.Digest != convlog.MediaDigest(big) {
		t.Fatalf("an oversized file is listed, not stored: %+v", media)
	}
	if files, _ := filepath.Glob(filepath.Join(logDir, "media", "*", "*")); len(files) != 0 {
		t.Fatalf("nothing should be stored: %v", files)
	}
}

// A URL attachment is kept as its link: the gateway never fetched the bytes.
func TestRequestContentURLAttachmentKeepsLink(t *testing.T) {
	stub, srv, _, logDir := newContentServer(t, config.ContentAll)
	cookie := adminCookie(t, srv)
	answerOK(stub)
	const link = "https://example.com/files/spec.pdf"
	user, _ := json.Marshal([]map[string]any{
		{"type": "text", "text": "read this"},
		{"type": "file", "file": map[string]string{"filename": "spec.pdf", "file_url": link}},
	})
	response := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":`+string(user)+`}]}`)
	blocks := fetchMediaContent(t, srv, response.Header().Get("X-Request-Id"), cookie).Messages[0].Blocks
	if len(blocks) != 2 || len(blocks[1].Media) != 1 {
		t.Fatalf("the file must be listed: %+v", blocks)
	}
	media := blocks[1].Media[0]
	if media.URL != link || media.Stored || media.Digest != "" || media.Kind != "file" || media.Name != "spec.pdf" {
		t.Fatalf("a URL attachment keeps its link only: %+v", media)
	}
	if files, _ := filepath.Glob(filepath.Join(logDir, "media", "*", "*")); len(files) != 0 {
		t.Fatalf("nothing should be stored: %v", files)
	}
}
