package quick

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"quick2api/internal/chat"
)

// historyEvents converts a completed conversation prefix into Quick's native
// session events. Images are intentionally not replayed: Quick's stored history
// has no image blocks, and the caller's uploadable bytes only exist for the
// current turn.
func historyEvents(messages []chat.Message, thread string) ([]map[string]any, error) {
	if thread == "" {
		return nil, fmt.Errorf("history import requires a session id")
	}
	device := outpostName(thread)
	type call struct {
		messageID string
		wireName  string
	}
	pending := make(map[string]call)
	events := make([]map[string]any, 0, len(messages)*2)
	push := func(kind, messageID string, data map[string]any) {
		seed := fmt.Sprintf("%d:%s:%s:%v", len(events), kind, messageID, data)
		events = append(events, map[string]any{
			"id":                     identity("evt", thread, seed),
			"type":                   kind,
			"session_id":             thread,
			"message_id":             messageID,
			"thread_id":              nil,
			"root_group_id":          nil,
			"server_sequence_number": nil,
			"data":                   data,
		})
	}

	for index, message := range messages {
		if index == 0 && message.Role != "user" {
			return nil, fmt.Errorf("imported history must start with a user message")
		}
		encoded, _ := json.Marshal(message)
		messageID := identity("msg", thread, fmt.Sprintf("%d:%s", index, encoded))
		switch message.Role {
		case "user":
			text := ""
			results := 0
			sawText := false
			for _, block := range message.Blocks {
				switch block.Type {
				case "text":
					if text != "" && sawText {
						text += "\n"
					}
					text += block.Text
					sawText = true
				case "image":
					// Not replayable; nothing to import.
				case "tool_result":
					if sawText {
						return nil, fmt.Errorf("cannot import user text before tool results; Quick history places results first")
					}
					previous, ok := pending[block.ToolUseID]
					if !ok {
						return nil, fmt.Errorf("history tool_result has no matching tool_use")
					}
					delete(pending, block.ToolUseID)
					content := make([]map[string]any, 0, len(block.Content))
					fallback := ""
					for _, part := range block.Content {
						text := part.Text
						if part.Type == "image" {
							// The bytes cannot be imported; runTurn attaches the
							// latest results' images to the continuation message.
							text = "[image]"
						}
						content = append(content, map[string]any{"text": text})
						fallback += text
					}
					if len(content) == 0 {
						content = []map[string]any{{"text": ""}}
					}
					status := "success"
					if block.IsError {
						status = "error"
					}
					push("tool_result", previous.messageID, map[string]any{
						"tool_use_id": block.ToolUseID,
						"tool_name":   previous.wireName,
						"result":      fallback,
						"status":      status,
					})
					push("tool_result_projection", previous.messageID, map[string]any{
						"tool_use_id": block.ToolUseID,
						"tool_name":   previous.wireName,
						"result":      fallback,
						"content":     content,
						"status":      status,
					})
					results++
				default:
					return nil, fmt.Errorf("unsupported user block %q in imported history", block.Type)
				}
			}
			if len(pending) > 0 {
				return nil, fmt.Errorf("imported user history is missing tool results")
			}
			if text != "" {
				push("message_user", messageID, map[string]any{"content": text, "attachments": []any{}})
			} else if results == 0 {
				return nil, fmt.Errorf("imported user message has no text or tool results")
			}
		case "assistant":
			if len(pending) > 0 {
				return nil, fmt.Errorf("assistant history appears before all required tool results")
			}
			text := ""
			toolsStarted := false
			push("message_assistant_start", messageID, map[string]any{})
			for _, block := range message.Blocks {
				switch block.Type {
				case "text":
					if toolsStarted && block.Text != "" {
						return nil, fmt.Errorf("cannot import assistant text after a tool_use; Quick history places text before tools")
					}
					text += block.Text
				case "tool_use":
					toolsStarted = true
					if block.ID == "" || block.Name == "" {
						return nil, fmt.Errorf("imported tool_use is missing an id or name")
					}
					input := block.Input
					if len(input) == 0 || !json.Valid(input) {
						input = json.RawMessage("{}")
					}
					var object map[string]any
					if err := json.Unmarshal(input, &object); err != nil {
						return nil, fmt.Errorf("imported tool_use input is not an object")
					}
					wire := modelToolName(device, block.Name)
					push("tool_start", messageID, map[string]any{"tool_use_id": block.ID, "tool_name": wire})
					push("tool_arguments", messageID, map[string]any{"tool_use_id": block.ID, "arguments": object})
					pending[block.ID] = call{messageID: messageID, wireName: wire}
				case "image":
				default:
					return nil, fmt.Errorf("unsupported assistant block %q in imported history", block.Type)
				}
			}
			if text == "" && !toolsStarted {
				return nil, fmt.Errorf("imported assistant message has no text or tools")
			}
			push("message_assistant_complete", messageID, map[string]any{"full_content": text})
		default:
			return nil, fmt.Errorf("imported history supports user and assistant roles only")
		}
	}
	if len(pending) > 0 {
		return nil, fmt.Errorf("cannot import history with unresolved tool calls")
	}
	return events, nil
}

func identity(prefix, thread, value string) string {
	sum := sha256.Sum256([]byte(thread + "\x00" + value))
	return prefix + "-" + hex.EncodeToString(sum[:])[:32]
}
