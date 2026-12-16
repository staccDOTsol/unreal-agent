package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// lastUserModelCommand inspects the final user message of a Responses or Chat
// Completions request. If it starts with `/model`, the gateway answers locally
// and never sends the line upstream.
func (server *Server) lastUserModelCommand(decoded map[string]any) (string, bool) {
	text := lastUserText(decoded)
	if text == "" {
		return "", false
	}
	return server.modelCommand(text)
}

func lastUserText(decoded map[string]any) string {
	// Chat Completions: messages[] with roles.
	if messages := asSlice(decoded["messages"]); len(messages) > 0 {
		for i := len(messages) - 1; i >= 0; i-- {
			message := asMap(messages[i])
			if asString(message["role"]) != "user" {
				continue
			}
			return contentString(message["content"])
		}
	}
	// Responses: input can be a string or an item list.
	switch input := decoded["input"].(type) {
	case string:
		return input
	case []any:
		for i := len(input) - 1; i >= 0; i-- {
			item := asMap(input[i])
			role := asString(item["role"])
			if role != "" && role != "user" {
				continue
			}
			if text := contentString(item["content"]); text != "" {
				return text
			}
		}
	}
	return ""
}

func contentString(content any) string {
	switch value := content.(type) {
	case string:
		return value
	case []any:
		var builder strings.Builder
		for _, raw := range value {
			part := asMap(raw)
			kind := asString(part["type"])
			if kind == "text" || kind == "input_text" || kind == "output_text" {
				builder.WriteString(asString(part["text"]))
			}
		}
		return builder.String()
	}
	return ""
}

// writeTextReply answers a locally handled line in the caller's wire format.
func (server *Server) writeTextReply(w http.ResponseWriter, wire, reply string, stream bool, requestedModel string) {
	effective := server.effectiveConfig()
	model := requestedModel
	if model == "" {
		model = effective.DefaultModel
	}
	if wire == "responses" {
		output := []any{map[string]any{
			"id": newID("msg_"), "type": "message", "status": "completed", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": reply, "annotations": []any{}, "logprobs": []any{}}},
		}}
		if stream {
			writeSSEHeaders(w)
			flusher, _ := w.(http.Flusher)
			response := map[string]any{
				"id": newID("resp_"), "object": "response", "created_at": nowUnix(), "status": "completed",
				"error": nil, "incomplete_details": nil, "instructions": nil, "max_output_tokens": nil,
				"model": model, "output": output, "parallel_tool_calls": true, "previous_response_id": nil,
				"reasoning": map[string]any{"effort": nil, "summary": nil}, "store": false,
				"temperature": nil, "text": map[string]any{"format": map[string]any{"type": "text"}},
				"tool_choice": "auto", "tools": []any{}, "top_p": nil, "truncation": "disabled",
				"usage": map[string]any{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0},
				"user":  nil, "metadata": map[string]any{},
			}
			_ = writeSSEEvent(w, flusher, "response.created", map[string]any{"type": "response.created", "response": response})
			_ = writeSSEEvent(w, flusher, "response.output_item.added", map[string]any{
				"type": "response.output_item.added", "output_index": 0,
				"item": map[string]any{"id": newID("msg_"), "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}},
			})
			_ = writeSSEEvent(w, flusher, "response.output_text.delta", map[string]any{
				"type": "response.output_text.delta", "item_id": newID("msg_"), "output_index": 0, "content_index": 0, "delta": reply,
			})
			_ = writeSSEEvent(w, flusher, "response.output_text.done", map[string]any{
				"type": "response.output_text.done", "output_index": 0, "content_index": 0, "text": reply,
			})
			_ = writeSSEEvent(w, flusher, "response.output_item.done", map[string]any{
				"type": "response.output_item.done", "output_index": 0, "item": output[0],
			})
			_ = writeSSEEvent(w, flusher, "response.completed", map[string]any{"type": "response.completed", "response": response})
			return
		}
		writeJSON(w, 200, map[string]any{
			"id": newID("resp_"), "object": "response", "created_at": nowUnix(), "status": "completed",
			"error": nil, "incomplete_details": nil, "instructions": nil, "max_output_tokens": nil,
			"model": model, "output": output, "parallel_tool_calls": true, "previous_response_id": nil,
			"reasoning": map[string]any{"effort": nil, "summary": nil}, "store": false,
			"temperature": nil, "text": map[string]any{"format": map[string]any{"type": "text"}},
			"tool_choice": "auto", "tools": []any{}, "top_p": nil, "truncation": "disabled",
			"usage": map[string]any{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0},
			"user":  nil, "metadata": map[string]any{},
		})
		return
	}
	// Chat Completions reply.
	completion := map[string]any{
		"id": newID("chatcmpl_"), "object": "chat.completion", "created": nowUnix(), "model": model,
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": reply},
		}},
		"usage": map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
	}
	if stream {
		writeSSEHeaders(w)
		flusher, _ := w.(http.Flusher)
		chunk := map[string]any{
			"id": completion["id"], "object": "chat.completion.chunk", "created": completion["created"], "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": reply}, "finish_reason": nil}},
		}
		data, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		done := map[string]any{
			"id": completion["id"], "object": "chat.completion.chunk", "created": completion["created"], "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
		}
		data, _ = json.Marshal(done)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		return
	}
	writeJSON(w, 200, completion)
}

func nowUnix() int64 { return time.Now().Unix() }
