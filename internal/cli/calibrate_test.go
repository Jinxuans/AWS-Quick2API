package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"quick2api/internal/tokens"
)

// sampleFileText is a text of code, prose, numbers and CJK, about size bytes.
func sampleFileText(rng *rand.Rand, size int) string {
	pieces := []string{"func handleKeyInfo(w http.ResponseWriter, r *http.Request) {", "\treturn nil, err\n}", "The gateway forwards each request.",
		"网关把请求转发到账号池中的一个账号。", "| key | value |", "- item one", "SELECT id FROM accounts WHERE quota > 0;", "2026-12-13T10:48:42Z",
		"  \"tokens\": 58294,", "HTTPServer", "snake_case_name", "→ ✓", "🚀", "#!/bin/sh", "const maxSampleBytes = 12000"}
	var b strings.Builder
	for b.Len() < size {
		b.WriteString(pieces[rng.IntN(len(pieces))])
		b.WriteString([]string{" ", "\n", "\n\n", ""}[rng.IntN(4)])
	}
	return b.String()
}

// A run against a gateway whose prompt grows by a known count per measured
// text fits that count back and saves it where the gateway reads it: Quick's
// own prompt is found from the empty texts and subtracted, and every text is
// measured in the system prompt.
func TestCalibrateFitsWhatTheGatewayMeasures(t *testing.T) {
	truth := tokens.Builtin()
	const quickPrompt = 58000
	var probes atomic.Int64
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			System   string `json:"system"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.URL.Path != "/v1/messages" ||
			len(body.Messages) != 1 || body.Messages[0].Content != probeQuestion {
			http.Error(w, "unexpected probe", http.StatusBadRequest)
			return
		}
		text, ok := strings.CutPrefix(body.System, probeOpen)
		text, closed := strings.CutSuffix(text, probeClose)
		if !ok || !closed {
			http.Error(w, "unframed text", http.StatusBadRequest)
			return
		}
		probes.Add(1)
		prompt := quickPrompt + truth.Text(text)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"stop_reason": "end_turn",
			"content":     []any{map[string]any{"type": "text", "text": "OK"}},
			"usage":       map[string]any{"input_tokens": 4, "cache_read_input_tokens": prompt - 104, "cache_creation_input_tokens": 100, "output_tokens": 1},
		})
	}))
	defer gateway.Close()

	dir := t.TempDir()
	rng := rand.New(rand.NewPCG(3, 4))
	for i := range 60 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("sample%02d.md", i)), []byte(sampleFileText(rng, 1500+rng.IntN(3000))), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), tokens.CalibrationFile)
	var report bytes.Buffer
	args := []string{"-base", gateway.URL, "-key", "k", "-logs=false", "-samples", dir, "-n", "40", "-concurrency", "8", "-out", out}
	if err := runCalibrate(args, &report); err != nil {
		t.Fatalf("%v\n%s", err, report.String())
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var saved tokens.Calibration
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Baseline != quickPrompt || saved.Samples < 40 || saved.Accuracy.Scored < 40 || saved.Accuracy.MeanAbsError > 0.01 {
		t.Fatalf("saved calibration = %+v\n%s", saved, report.String())
	}
	if n := probes.Load(); n < int64(saved.Samples) {
		t.Fatalf("%d probes for %d texts", n, saved.Samples)
	}
	counter, err := tokens.Load(out)
	if err != nil {
		t.Fatal(err)
	}
	fresh := sampleFileText(rand.New(rand.NewPCG(9, 9)), 4000)
	if got, want := counter.Text(fresh), truth.Text(fresh); math.Abs(float64(got-want)) > 0.01*float64(want) {
		t.Fatalf("the saved calibration counts %d tokens where the gateway measured %d", got, want)
	}
}

// A long text is cut at line breaks and never inside a character.
func TestWindowCutsWholeCharacters(t *testing.T) {
	text := strings.Repeat("网关把请求转发到账号池中的一个账号🚀\n", 2000)
	rng := rand.New(rand.NewPCG(5, 6))
	for range 50 {
		piece := window(text, rng)
		if len(piece) > maxSampleBytes || !strings.HasPrefix(piece, "网关") || strings.ContainsRune(piece, '\uFFFD') {
			t.Fatalf("window = %d bytes starting %q", len(piece), piece[:min(len(piece), 12)])
		}
	}
}
