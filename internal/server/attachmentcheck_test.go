package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/config"
)

// wavProbe is how a client checked in production whether the API takes
// audio: half a second of 16 kHz mono silence, sent as an image.
var wavProbe = append([]byte("RIFF\x24\x3e\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x00\x3e\x00\x00"),
	make([]byte, 16000)...)

// A request none of whose attachments can reach Quick is answered at once, in
// every protocol, with a 400 that names the attachment and the reason. It
// takes no account, connection or request of its key, and the console shows
// it like any failed request, its attachment stored as the WAV it is.
func TestUnsendableAttachmentsAreRefusedBeforeAnAccount(t *testing.T) {
	stub, srv, _, _ := newContentServer(t, config.ContentAll)
	cookie := adminCookie(t, srv)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { t.Error("a refused request reached Quick") }
	audio := base64.StdEncoding.EncodeToString(wavProbe)
	messages := `{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":[
		{"type":"text","text":"Ответь одним словом: ok"},
		{"type":"image","source":{"type":"base64","media_type":"audio/wav","data":"` + audio + `"}}]}]}`
	chat := `{"model":"quick-opus-5.5","messages":[{"role":"user","content":[
		{"type":"text","text":"Ответь одним словом: ok"},
		{"type":"image_url","image_url":{"url":"data:audio/wav;base64,` + audio + `"}}]}]}`
	responses := `{"model":"quick-opus-5.5","input":[{"role":"user","content":[
		{"type":"input_text","text":"Ответь одним словом: ok"},
		{"type":"input_image","image_url":"data:audio/wav;base64,` + audio + `"}]}]}`

	var ids []string
	for _, c := range []struct{ name, path, body string }{
		{"messages", "/v1/messages", messages},
		{"messages stream", "/v1/messages", strings.Replace(messages, `{`, `{"stream":true,`, 1)},
		{"chat", "/v1/chat/completions", chat},
		{"responses", "/v1/responses", responses},
	} {
		response := postAPI(srv, c.path, c.body)
		id := response.Header().Get("X-Request-Id")
		var body struct {
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(response.Body.Bytes(), &body)
		if response.Code != http.StatusBadRequest || body.Error.Type != "invalid_request_error" || id == "" ||
			!strings.Contains(body.Error.Message, "attachment 1: unsupported image type audio/wav (send PNG, JPEG, GIF, WebP, BMP or TIFF)") ||
			!strings.HasSuffix(body.Error.Message, "(request id: "+id+")") {
			t.Fatalf("%s: %d %s, want a 400 that names the attachment and the reason", c.name, response.Code, response.Body.String())
		}
		ids = append(ids, id)
	}

	stub.mu.Lock()
	dials := stub.dials
	stub.mu.Unlock()
	if dials != 0 {
		t.Fatalf("refused requests dialed %d Quick connections", dials)
	}
	if _, usage := srv.keys.Lookup("sk-test"); usage.Requests != 0 || usage.DayRequests != 0 {
		t.Fatalf("a refused request counted toward its key: %+v", usage)
	}

	code, detail, _ := getDetail(t, srv, ids[0])
	ends := eventsOfType(detail.Events, "turn_end")
	if code != http.StatusOK || len(eventsOfType(detail.Events, "attempt")) != 0 || len(ends) != 1 ||
		ends[0]["status"] != "invalid_request" || ends[0]["http"] != float64(http.StatusBadRequest) || ends[0]["close"] != nil {
		t.Fatalf("the console must show the refusal, with no attempt and no session closed: %d %v", code, detail.Events)
	}
	if msg, _ := ends[0]["error"].(map[string]any)["msg"].(string); !strings.Contains(msg, "audio/wav") {
		t.Fatalf("the log must keep the reason: %v", ends[0])
	}

	blocks := fetchMediaContent(t, srv, ids[0], cookie).Messages[0].Blocks
	if len(blocks) != 2 || len(blocks[1].Media) != 1 || !blocks[1].Media[0].Stored {
		t.Fatalf("the audio must be recorded with the request: %+v", blocks)
	}
	media := blocks[1].Media[0]
	got := getMedia(srv, "digest="+media.Digest+"&name="+media.Name, cookie)
	if got.Code != http.StatusOK || got.Header().Get("Content-Type") != "application/octet-stream" ||
		!strings.Contains(got.Header().Get("Content-Disposition"), "filename=image-1.wav") {
		t.Fatalf("audio sent as %s must download as the WAV it is: %d %v", media.Name, got.Code, got.Header())
	}
}
