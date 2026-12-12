package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// RunSmoke checks a running gateway the way a customer's client would. Every
// check sends a real request through the account pool and consumes real quota.
func RunSmoke(args []string) error {
	return runSmoke(args, os.Stdout)
}

// RunSmokeTo is RunSmoke with an explicit report writer; the in-process tests
// drive it against the gateway stub.
func RunSmokeTo(args []string, out io.Writer) error {
	return runSmoke(args, out)
}

type smokeClient struct {
	base  string
	key   string
	model string
	http  *http.Client
}

func runSmoke(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("smoke", flag.ContinueOnError)
	base := fs.String("base", "http://127.0.0.1:18082", "running gateway base URL")
	key := fs.String("key", "", "inference API key, sent as a real client")
	model := fs.String("model", "quick-fast", "model for the chat checks")
	timeout := fs.Duration("timeout", 120*time.Second, "deadline for each check separately")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*key) == "" {
		return errors.New("-key is required")
	}
	c := &smokeClient{
		base:  strings.TrimRight(*base, "/"),
		key:   strings.TrimSpace(*key),
		model: *model,
		// No Client.Timeout: it would bound reading a whole streamed body.
		// Every request is canceled by its check's context instead.
		http: &http.Client{},
	}
	fmt.Fprintf(out, "quick2api smoke -> %s (model %s)\n", c.base, c.model)
	fmt.Fprintln(out, "WARNING: every check sends real requests to the gateway and consumes account quota.")
	checks := []struct {
		name string
		run  func(context.Context) (string, error)
	}{
		{"models", c.checkModels},
		{"key", c.checkKey},
		{"chat non-stream", c.checkChat},
		{"chat stream", c.checkChatStream},
		{"messages non-stream", c.checkMessages},
		{"messages stream", c.checkMessagesStream},
		{"count tokens", c.checkCountTokens},
		{"responses", c.checkResponses},
		{"tool round trip (chat)", c.checkChatTools},
		{"tool round trip (messages)", c.checkMessagesTools},
		{"bad key", c.checkBadKey},
	}
	failed := 0
	for _, check := range checks {
		// A real-session TTFT is 8-20 s and a tool check is two turns, so a
		// single deadline over all checks would cut the later ones off.
		// Each check gets the full -timeout for itself.
		ctx, cancel := context.WithTimeout(context.Background(), *timeout)
		start := time.Now()
		detail, err := check.run(ctx)
		cancel()
		elapsed := time.Since(start).Round(time.Millisecond)
		if err != nil {
			failed++
			fmt.Fprintf(out, "FAIL %-26s %8s  %v\n", check.name, elapsed, err)
			continue
		}
		fmt.Fprintf(out, "PASS %-26s %8s  %s\n", check.name, elapsed, detail)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d smoke checks failed", failed, len(checks))
	}
	return nil
}

// anthropicHeaders selects the key the way Anthropic clients send it; the
// gateway answers with Anthropic-shaped errors and model lists on these paths.
func (c *smokeClient) anthropicHeaders() map[string]string {
	return map[string]string{"x-api-key": c.key, "anthropic-version": "2023-06-01"}
}

// request performs one JSON call. A header carrying x-api-key replaces the
// bearer header, so the Anthropic checks test that authentication path.
func (c *smokeClient) request(ctx context.Context, method, path string, body any, hdr map[string]string) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	if hdr["x-api-key"] == "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	} else {
		req.Header.Set("x-api-key", hdr["x-api-key"])
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		if k != "x-api-key" {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

// sseFrame is one server-sent event: the event name (empty for OpenAI's bare
// data frames) and the joined data lines.
type sseFrame struct {
	event string
	data  string
}

// stream posts body and hands every SSE frame to fn, in order. Malformed
// lines and a non-200 answer fail the check instead of being skipped.
func (c *smokeClient) stream(ctx context.Context, path string, body any, hdr map[string]string, fn func(sseFrame) error) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if hdr["x-api-key"] == "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	} else {
		req.Header.Set("x-api-key", hdr["x-api-key"])
	}
	for k, v := range hdr {
		if k != "x-api-key" {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return fmt.Errorf("status %d: %s", resp.StatusCode, snippet(data))
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	var event string
	var data []string
	flush := func() error {
		if event == "" && len(data) == 0 {
			return nil
		}
		frame := sseFrame{event: event, data: strings.Join(data, "\n")}
		event, data = "", nil
		return fn(frame)
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, ":"):
			// Keep-alive comment.
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		default:
			return fmt.Errorf("malformed SSE line %q", line)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return flush()
}

func snippet(data []byte) string {
	text := strings.TrimSpace(string(data))
	if len(text) > 300 {
		text = text[:300] + "..."
	}
	if text == "" {
		return "(empty body)"
	}
	return text
}

func (c *smokeClient) checkModels(ctx context.Context) (string, error) {
	status, data, err := c.request(ctx, http.MethodGet, "/v1/models", nil, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("OpenAI shape: status %d: %s", status, snippet(data))
	}
	var openai struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &openai); err != nil {
		return "", fmt.Errorf("OpenAI shape: %w", err)
	}
	if openai.Object != "list" || len(openai.Data) == 0 || openai.Data[0].ID == "" {
		return "", fmt.Errorf("OpenAI shape: object=%q models=%d", openai.Object, len(openai.Data))
	}

	status, data, err = c.request(ctx, http.MethodGet, "/v1/models", nil, c.anthropicHeaders())
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("Anthropic shape: status %d: %s", status, snippet(data))
	}
	var anthropic struct {
		Data []struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"data"`
		HasMore *bool `json:"has_more"`
	}
	if err := json.Unmarshal(data, &anthropic); err != nil {
		return "", fmt.Errorf("Anthropic shape: %w", err)
	}
	if len(anthropic.Data) == 0 || anthropic.HasMore == nil {
		return "", fmt.Errorf("Anthropic shape: %d models", len(anthropic.Data))
	}
	for _, model := range anthropic.Data {
		if model.Type != "model" || model.ID == "" {
			return "", fmt.Errorf("Anthropic shape: model %q has type %q", model.ID, model.Type)
		}
	}
	return fmt.Sprintf("openai %d models, anthropic %d models", len(openai.Data), len(anthropic.Data)), nil
}

func (c *smokeClient) checkKey(ctx context.Context) (string, error) {
	status, data, err := c.request(ctx, http.MethodGet, "/v1/key", nil, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("status %d: %s", status, snippet(data))
	}
	var info struct {
		Daily struct {
			ResetsAt string `json:"resets_at"`
		} `json:"daily_requests"`
		Usage struct {
			Today struct {
				Requests int   `json:"requests"`
				Tokens   int64 `json:"tokens"`
			} `json:"today"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return "", err
	}
	if info.Daily.ResetsAt == "" {
		return "", errors.New("daily_requests.resets_at is missing")
	}
	return fmt.Sprintf("today requests=%d tokens=%d", info.Usage.Today.Requests, info.Usage.Today.Tokens), nil
}

func (c *smokeClient) chatBody(stream bool) map[string]any {
	body := map[string]any{
		"model": c.model,
		"messages": []any{
			map[string]any{"role": "user", "content": "Reply with the single word pong."},
		},
		"max_tokens": 32,
	}
	if stream {
		body["stream"] = true
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	return body
}

func (c *smokeClient) checkChat(ctx context.Context) (string, error) {
	status, data, err := c.request(ctx, http.MethodPost, "/v1/chat/completions", c.chatBody(false), nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("status %d: %s", status, snippet(data))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
			Total      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", err
	}
	if len(out.Choices) == 0 || strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return "", errors.New("no message content")
	}
	if out.Usage.Total <= 0 {
		return "", errors.New("usage.total_tokens is zero or missing")
	}
	return fmt.Sprintf("usage prompt=%d completion=%d total=%d", out.Usage.Prompt, out.Usage.Completion, out.Usage.Total), nil
}

func (c *smokeClient) checkChatStream(ctx context.Context) (string, error) {
	var text strings.Builder
	var usage struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
		Total      int `json:"total_tokens"`
	}
	done := false
	err := c.stream(ctx, "/v1/chat/completions", c.chatBody(true), nil, func(frame sseFrame) error {
		if frame.data == "[DONE]" {
			done = true
			return nil
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				Prompt     int `json:"prompt_tokens"`
				Completion int `json:"completion_tokens"`
				Total      int `json:"total_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(frame.data), &chunk); err != nil {
			return fmt.Errorf("chunk is not JSON: %w", err)
		}
		for _, choice := range chunk.Choices {
			text.WriteString(choice.Delta.Content)
		}
		if chunk.Usage != nil {
			usage.Prompt, usage.Completion, usage.Total = chunk.Usage.Prompt, chunk.Usage.Completion, chunk.Usage.Total
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if !done {
		return "", errors.New("stream ended without data: [DONE]")
	}
	if strings.TrimSpace(text.String()) == "" {
		return "", errors.New("stream carried no text")
	}
	if usage.Total <= 0 {
		return "", errors.New("include_usage carried no total_tokens")
	}
	return fmt.Sprintf("usage prompt=%d completion=%d total=%d", usage.Prompt, usage.Completion, usage.Total), nil
}

func (c *smokeClient) messagesBody(stream bool) map[string]any {
	body := map[string]any{
		"model":      c.model,
		"max_tokens": 32,
		"messages": []any{
			map[string]any{"role": "user", "content": "Reply with the single word pong."},
		},
	}
	if stream {
		body["stream"] = true
	}
	return body
}

func (c *smokeClient) checkMessages(ctx context.Context) (string, error) {
	status, data, err := c.request(ctx, http.MethodPost, "/v1/messages", c.messagesBody(false), c.anthropicHeaders())
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("status %d: %s", status, snippet(data))
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			Input  int `json:"input_tokens"`
			Output int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", err
	}
	text := ""
	for _, block := range out.Content {
		if block.Type == "text" {
			text += block.Text
		}
	}
	if strings.TrimSpace(text) == "" {
		return "", errors.New("no text block")
	}
	if out.Usage.Input <= 0 || out.Usage.Output <= 0 {
		return "", fmt.Errorf("usage input=%d output=%d", out.Usage.Input, out.Usage.Output)
	}
	return fmt.Sprintf("usage input=%d output=%d", out.Usage.Input, out.Usage.Output), nil
}

func (c *smokeClient) checkMessagesStream(ctx context.Context) (string, error) {
	var events []string
	var text strings.Builder
	var input, output int
	err := c.stream(ctx, "/v1/messages", c.messagesBody(true), c.anthropicHeaders(), func(frame sseFrame) error {
		var envelope struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(frame.data), &envelope); err != nil {
			return fmt.Errorf("%s payload is not JSON: %w", frame.event, err)
		}
		if frame.event != "" && frame.event != envelope.Type {
			return fmt.Errorf("event %q carries type %q", frame.event, envelope.Type)
		}
		events = append(events, envelope.Type)
		switch envelope.Type {
		case "message_start":
		case "content_block_delta":
			var delta struct {
				Delta struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"delta"`
			}
			if err := json.Unmarshal([]byte(frame.data), &delta); err != nil {
				return err
			}
			if delta.Delta.Type == "text_delta" {
				text.WriteString(delta.Delta.Text)
			}
		case "message_delta":
			var end struct {
				Usage struct {
					Input  int `json:"input_tokens"`
					Output int `json:"output_tokens"`
				} `json:"usage"`
			}
			if err := json.Unmarshal([]byte(frame.data), &end); err != nil {
				return err
			}
			input, output = end.Usage.Input, end.Usage.Output
		case "message_stop":
		case "error":
			return fmt.Errorf("stream error event: %s", snippet([]byte(frame.data)))
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(events) < 3 || events[0] != "message_start" || events[len(events)-1] != "message_stop" {
		return "", fmt.Errorf("event order %v", events)
	}
	deltaAt, stopAt := -1, -1
	for i, name := range events {
		if name == "message_delta" {
			deltaAt = i
		}
		if name == "message_stop" {
			stopAt = i
		}
	}
	if deltaAt < 0 || stopAt < 0 || deltaAt > stopAt {
		return "", fmt.Errorf("no message_delta before message_stop: %v", events)
	}
	if strings.TrimSpace(text.String()) == "" {
		return "", errors.New("stream carried no text_delta")
	}
	if input <= 0 || output <= 0 {
		return "", fmt.Errorf("message_delta usage input=%d output=%d", input, output)
	}
	return fmt.Sprintf("usage input=%d output=%d events=%d", input, output, len(events)), nil
}

func (c *smokeClient) checkCountTokens(ctx context.Context) (string, error) {
	body := map[string]any{
		"model": c.model,
		"messages": []any{
			map[string]any{"role": "user", "content": "Count the tokens of this sentence."},
		},
	}
	status, data, err := c.request(ctx, http.MethodPost, "/v1/messages/count_tokens", body, c.anthropicHeaders())
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("status %d: %s", status, snippet(data))
	}
	var out struct {
		Input int `json:"input_tokens"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", err
	}
	if out.Input <= 0 {
		return "", errors.New("input_tokens is zero")
	}
	return fmt.Sprintf("input_tokens=%d", out.Input), nil
}

// responsesTurn posts one streamed Responses turn and returns the response id
// and reported total tokens.
func (c *smokeClient) responsesTurn(ctx context.Context, body map[string]any) (string, int, error) {
	id := ""
	total := 0
	created, completed := false, false
	err := c.stream(ctx, "/v1/responses", body, nil, func(frame sseFrame) error {
		var envelope struct {
			Type     string `json:"type"`
			Response struct {
				ID    string `json:"id"`
				Usage *struct {
					Total int `json:"total_tokens"`
				} `json:"usage"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(frame.data), &envelope); err != nil {
			return fmt.Errorf("%s payload is not JSON: %w", frame.event, err)
		}
		switch envelope.Type {
		case "response.created":
			created = true
			id = envelope.Response.ID
		case "response.completed":
			completed = true
			if envelope.Response.Usage != nil {
				total = envelope.Response.Usage.Total
			}
		case "response.failed", "response.incomplete":
			return fmt.Errorf("terminal event %s", envelope.Type)
		}
		return nil
	})
	if err != nil {
		return "", 0, err
	}
	if !created || !completed {
		return "", 0, fmt.Errorf("events created=%v completed=%v", created, completed)
	}
	if id == "" {
		return "", 0, errors.New("response.created carried no id")
	}
	if total <= 0 {
		return "", 0, errors.New("response.completed carried no usage")
	}
	return id, total, nil
}

func (c *smokeClient) checkResponses(ctx context.Context) (string, error) {
	id, total, err := c.responsesTurn(ctx, map[string]any{
		"model": c.model, "stream": true, "input": "Reply with the single word pong.",
	})
	if err != nil {
		return "", err
	}
	id2, total2, err := c.responsesTurn(ctx, map[string]any{
		"model": c.model, "stream": true, "previous_response_id": id, "input": "And again.",
	})
	if err != nil {
		return "", fmt.Errorf("second turn: %w", err)
	}
	status, data, err := c.request(ctx, http.MethodGet, "/v1/responses/"+id2, nil, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("GET: status %d: %s", status, snippet(data))
	}
	var got struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		return "", err
	}
	if got.ID != id2 {
		return "", fmt.Errorf("GET returned id %q, want %q", got.ID, id2)
	}
	status, data, err = c.request(ctx, http.MethodDelete, "/v1/responses/"+id2, nil, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("DELETE: status %d: %s", status, snippet(data))
	}
	var deleted struct {
		Deleted bool `json:"deleted"`
	}
	if err := json.Unmarshal(data, &deleted); err != nil {
		return "", err
	}
	if !deleted.Deleted {
		return "", errors.New("DELETE did not report deleted=true")
	}
	return fmt.Sprintf("usage total=%d+%d", total, total2), nil
}

func getTimeTools(anthropic bool) []any {
	parameters := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"timezone": map[string]any{"type": "string", "description": "IANA time zone"},
		},
	}
	if anthropic {
		return []any{map[string]any{
			"name": "get_time", "description": "Return the current time.", "input_schema": parameters,
		}}
	}
	return []any{map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "get_time", "description": "Return the current time.", "parameters": parameters,
		},
	}}
}

func (c *smokeClient) checkChatTools(ctx context.Context) (string, error) {
	first := map[string]any{
		"model": c.model,
		"messages": []any{
			map[string]any{"role": "user", "content": "What time is it? Use the get_time tool."},
		},
		"tools":      getTimeTools(false),
		"max_tokens": 64,
	}
	status, data, err := c.request(ctx, http.MethodPost, "/v1/chat/completions", first, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("tool turn: status %d: %s", status, snippet(data))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", err
	}
	if len(out.Choices) == 0 || len(out.Choices[0].Message.ToolCalls) == 0 {
		return "", errors.New("no tool_calls in the answer")
	}
	call := out.Choices[0].Message.ToolCalls[0]
	if call.Function.Name != "get_time" || call.ID == "" {
		return "", fmt.Errorf("tool call name=%q id=%q", call.Function.Name, call.ID)
	}
	second := map[string]any{
		"model": c.model,
		"messages": []any{
			map[string]any{"role": "user", "content": "What time is it? Use the get_time tool."},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{call}},
			map[string]any{"role": "tool", "tool_call_id": call.ID, "content": "12:00 UTC"},
		},
		"tools":      getTimeTools(false),
		"max_tokens": 64,
	}
	status, data, err = c.request(ctx, http.MethodPost, "/v1/chat/completions", second, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("tool result turn: status %d: %s", status, snippet(data))
	}
	var final struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &final); err != nil {
		return "", err
	}
	if len(final.Choices) == 0 || strings.TrimSpace(final.Choices[0].Message.Content) == "" {
		return "", errors.New("no final text after the tool result")
	}
	return fmt.Sprintf("tool %s, final %q", call.Function.Name, truncate(final.Choices[0].Message.Content)), nil
}

func (c *smokeClient) checkMessagesTools(ctx context.Context) (string, error) {
	first := map[string]any{
		"model":      c.model,
		"max_tokens": 64,
		"tools":      getTimeTools(true),
		"messages": []any{
			map[string]any{"role": "user", "content": "What time is it? Use the get_time tool."},
		},
	}
	status, data, err := c.request(ctx, http.MethodPost, "/v1/messages", first, c.anthropicHeaders())
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("tool turn: status %d: %s", status, snippet(data))
	}
	var out struct {
		Content []struct {
			Type  string          `json:"type"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", err
	}
	var use *struct {
		Type  string          `json:"type"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	for i := range out.Content {
		if out.Content[i].Type == "tool_use" {
			use = &out.Content[i]
			break
		}
	}
	if use == nil || use.Name != "get_time" || use.ID == "" {
		return "", fmt.Errorf("no tool_use block (content %d blocks)", len(out.Content))
	}
	second := map[string]any{
		"model":      c.model,
		"max_tokens": 64,
		"tools":      getTimeTools(true),
		"messages": []any{
			map[string]any{"role": "user", "content": "What time is it? Use the get_time tool."},
			map[string]any{"role": "assistant", "content": []any{map[string]any{
				"type": "tool_use", "id": use.ID, "name": use.Name, "input": use.Input,
			}}},
			map[string]any{"role": "user", "content": []any{map[string]any{
				"type": "tool_result", "tool_use_id": use.ID, "content": "12:00 UTC",
			}}},
		},
	}
	status, data, err = c.request(ctx, http.MethodPost, "/v1/messages", second, c.anthropicHeaders())
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("tool result turn: status %d: %s", status, snippet(data))
	}
	var final struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(data, &final); err != nil {
		return "", err
	}
	text := ""
	for _, block := range final.Content {
		if block.Type == "text" {
			text += block.Text
		}
	}
	if strings.TrimSpace(text) == "" {
		return "", errors.New("no final text after the tool result")
	}
	return fmt.Sprintf("tool %s, final %q", use.Name, truncate(text)), nil
}

func truncate(text string) string {
	text = strings.TrimSpace(text)
	if len(text) > 40 {
		return text[:40] + "..."
	}
	return text
}

func (c *smokeClient) checkBadKey(ctx context.Context) (string, error) {
	bad := "quick2api-smoke-invalid-key"
	body := map[string]any{
		"model":      c.model,
		"max_tokens": 8,
		"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
	}
	status, data, err := c.request(ctx, http.MethodPost, "/v1/chat/completions", body, map[string]string{"Authorization": "Bearer " + bad})
	if err != nil {
		return "", err
	}
	if status != http.StatusUnauthorized {
		return "", fmt.Errorf("OpenAI: status %d: %s", status, snippet(data))
	}
	var openai struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &openai); err != nil {
		return "", fmt.Errorf("OpenAI shape: %w", err)
	}
	if openai.Error.Type != "authentication_error" {
		return "", fmt.Errorf("OpenAI shape: error.type=%q", openai.Error.Type)
	}

	status, data, err = c.request(ctx, http.MethodPost, "/v1/messages", body, map[string]string{"x-api-key": bad, "anthropic-version": "2023-06-01"})
	if err != nil {
		return "", err
	}
	if status != http.StatusUnauthorized {
		return "", fmt.Errorf("Anthropic: status %d: %s", status, snippet(data))
	}
	var anthropic struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &anthropic); err != nil {
		return "", fmt.Errorf("Anthropic shape: %w", err)
	}
	if anthropic.Type != "error" || anthropic.Error.Type != "authentication_error" {
		return "", fmt.Errorf("Anthropic shape: type=%q error.type=%q", anthropic.Type, anthropic.Error.Type)
	}
	return "both protocols answer 401 in their own shape", nil
}
