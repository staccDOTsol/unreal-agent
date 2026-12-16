package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

func newID(prefix string) string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%s%x", prefix, time.Now().UnixNano())
	}
	return prefix + hex.EncodeToString(buf[:])
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func responsesContentToChat(v any, _ string) any {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		texts := []string{}
		parts := []any{}
		hasImage := false
		for _, raw := range c {
			part := asMap(raw)
			kind := asString(part["type"])
			switch kind {
			case "input_text", "output_text", "text", "summary_text":
				text := asString(part["text"])
				texts = append(texts, text)
				parts = append(parts, map[string]any{"type": "text", "text": text})
			case "refusal":
				text := asString(part["refusal"])
				texts = append(texts, text)
				parts = append(parts, map[string]any{"type": "text", "text": text})
			case "input_image", "image_url":
				hasImage = true
				url := ""
				if u := asString(part["image_url"]); u != "" {
					url = u
				} else if u := asMap(part["image_url"]); len(u) > 0 {
					url = asString(u["url"])
				} else if u := asString(part["url"]); u != "" {
					url = u
				}
				parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
			default:
				if text := asString(part["text"]); text != "" {
					texts = append(texts, text)
					parts = append(parts, map[string]any{"type": "text", "text": text})
				}
			}
		}
		if hasImage {
			return parts
		}
		return strings.Join(texts, "")
	case map[string]any:
		return responsesContentToChat([]any{c}, "")
	}
	return ""
}

func chatContentToResponses(v any, role string) any {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		parts := []any{}
		hasImage := false
		for _, raw := range c {
			part := asMap(raw)
			kind := asString(part["type"])
			switch kind {
			case "text", "input_text", "output_text":
				parts = append(parts, map[string]any{"type": "input_text", "text": asString(part["text"])})
			case "image_url", "input_image":
				hasImage = true
				url := ""
				switch u := part["image_url"].(type) {
				case string:
					url = u
				case map[string]any:
					url = asString(u["url"])
				}
				if url == "" {
					url = asString(part["url"])
				}
				parts = append(parts, map[string]any{"type": "input_image", "image_url": url})
			default:
				if text := asString(part["text"]); text != "" {
					parts = append(parts, map[string]any{"type": "input_text", "text": text})
				}
			}
		}
		if !hasImage && role != "user" {
			texts := make([]string, 0, len(parts))
			for _, part := range parts {
				texts = append(texts, asString(asMap(part)["text"]))
			}
			return strings.Join(texts, "")
		}
		return parts
	}
	return ""
}

func responsesToolToChat(tool map[string]any) (map[string]any, bool) {
	switch asString(tool["type"]) {
	case "function":
		fn := map[string]any{"name": asString(tool["name"])}
		if desc := asString(tool["description"]); desc != "" {
			fn["description"] = desc
		}
		if params := tool["parameters"]; params != nil {
			fn["parameters"] = params
		} else {
			fn["parameters"] = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		if strict, ok := tool["strict"].(bool); ok {
			fn["strict"] = strict
		}
		return map[string]any{"type": "function", "function": fn}, true
	case "custom":
		name := asString(tool["name"])
		if name == "" {
			return nil, false
		}
		fn := map[string]any{
			"name":        name,
			"description": asString(tool["description"]),
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"input": map[string]any{"type": "string"},
				},
				"required": []string{"input"},
			},
		}
		return map[string]any{"type": "function", "function": fn}, true
	}
	return nil, false
}

func chatToolToResponses(tool map[string]any) (map[string]any, bool) {
	if asString(tool["type"]) != "function" {
		return nil, false
	}
	fn := asMap(tool["function"])
	if len(fn) == 0 {
		// Some newer clients send flat Responses-shaped tools after a rewrite.
		fn = tool
	}
	name := asString(fn["name"])
	if name == "" {
		return nil, false
	}
	out := map[string]any{"type": "function", "name": name, "strict": false}
	if desc := asString(fn["description"]); desc != "" {
		out["description"] = desc
	}
	if params := fn["parameters"]; params != nil {
		out["parameters"] = params
	} else {
		out["parameters"] = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	if strict, ok := fn["strict"].(bool); ok {
		out["strict"] = strict
	}
	return out, true
}

func responsesToolChoiceToChat(v any) any {
	switch choice := v.(type) {
	case string:
		return choice
	case map[string]any:
		if asString(choice["type"]) == "function" {
			name := asString(choice["name"])
			if name == "" {
				name = asString(asMap(choice["function"])["name"])
			}
			if name != "" {
				return map[string]any{"type": "function", "function": map[string]any{"name": name}}
			}
		}
	}
	return nil
}

func chatToolChoiceToResponses(v any) any {
	switch choice := v.(type) {
	case string:
		return choice
	case map[string]any:
		if asString(choice["type"]) == "function" {
			name := asString(asMap(choice["function"])["name"])
			if name == "" {
				name = asString(choice["name"])
			}
			if name != "" {
				return map[string]any{"type": "function", "name": name}
			}
		}
	}
	return nil
}

func responsesTextToChatResponseFormat(v any) any {
	text := asMap(v)
	format := asMap(text["format"])
	switch asString(format["type"]) {
	case "json_object":
		return map[string]any{"type": "json_object"}
	case "json_schema":
		schema := map[string]any{"name": firstNonEmpty(asString(format["name"]), "response"), "schema": format["schema"]}
		if strict, ok := format["strict"].(bool); ok {
			schema["strict"] = strict
		}
		return map[string]any{"type": "json_schema", "json_schema": schema}
	}
	return nil
}

func chatResponseFormatToResponses(v any) any {
	rf := asMap(v)
	switch asString(rf["type"]) {
	case "json_object":
		return map[string]any{"format": map[string]any{"type": "json_object"}}
	case "json_schema":
		js := asMap(rf["json_schema"])
		format := map[string]any{"type": "json_schema", "schema": js["schema"]}
		if name := asString(js["name"]); name != "" {
			format["name"] = name
		}
		if strict, ok := js["strict"].(bool); ok {
			format["strict"] = strict
		}
		return map[string]any{"format": format}
	}
	return nil
}

// responsesRequestToChat translates an OpenAI Responses request into a Chat
// Completions request for chat-only upstreams.
func responsesRequestToChat(req map[string]any, upstreamModel string) map[string]any {
	out := map[string]any{"model": upstreamModel}
	messages := []any{}
	if instructions := asString(req["instructions"]); strings.TrimSpace(instructions) != "" {
		messages = append(messages, map[string]any{"role": "system", "content": instructions})
	}
	appendToolCall := func(callID, name, arguments string) {
		call := map[string]any{"id": callID, "type": "function", "function": map[string]any{"name": name, "arguments": arguments}}
		if len(messages) > 0 {
			last := asMap(messages[len(messages)-1])
			if asString(last["role"]) == "assistant" {
				if existing, ok := last["tool_calls"].([]any); ok {
					last["tool_calls"] = append(existing, call)
					messages[len(messages)-1] = last
					return
				}
			}
		}
		messages = append(messages, map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{call}})
	}

	switch input := req["input"].(type) {
	case string:
		if input != "" {
			messages = append(messages, map[string]any{"role": "user", "content": input})
		}
	case []any:
		for _, raw := range input {
			item := asMap(raw)
			kind := asString(item["type"])
			switch kind {
			case "function_call":
				appendToolCall(asString(item["call_id"]), asString(item["name"]), asString(item["arguments"]))
			case "custom_tool_call":
				appendToolCall(asString(item["call_id"]), asString(item["name"]), asString(item["input"]))
			case "function_call_output", "custom_tool_call_output":
				output := item["output"]
				if kind == "custom_tool_call_output" {
					output = item["output"]
				}
				messages = append(messages, map[string]any{
					"role": "tool", "tool_call_id": asString(item["call_id"]),
					"content": responsesContentToChat(output, "tool"),
				})
			case "reasoning":
				// Chat upstreams cannot replay encrypted reasoning.
			default:
				role := asString(item["role"])
				if role == "" && kind == "message" {
					role = asString(item["role"])
				}
				if role == "" {
					continue
				}
				if role == "developer" {
					role = "system"
				}
				content := responsesContentToChat(item["content"], role)
				messages = append(messages, map[string]any{"role": role, "content": content})
			}
		}
	}
	if len(messages) > 0 {
		out["messages"] = messages
	} else {
		out["messages"] = []any{}
	}

	if toolsRaw, ok := req["tools"].([]any); ok {
		tools := []any{}
		for _, raw := range toolsRaw {
			if tool, ok := responsesToolToChat(asMap(raw)); ok {
				tools = append(tools, tool)
			}
		}
		if len(tools) > 0 {
			out["tools"] = tools
		}
	}
	if tc := responsesToolChoiceToChat(req["tool_choice"]); tc != nil {
		out["tool_choice"] = tc
	}
	if v, ok := req["max_output_tokens"]; ok && v != nil {
		out["max_tokens"] = v
	} else if v, ok := req["max_tokens"]; ok && v != nil {
		out["max_tokens"] = v
	}
	for _, key := range []string{"temperature", "top_p", "parallel_tool_calls"} {
		if v, ok := req[key]; ok && v != nil {
			out[key] = v
		}
	}
	if rf := responsesTextToChatResponseFormat(req["text"]); rf != nil {
		out["response_format"] = rf
	}
	stream := asBool(req["stream"])
	out["stream"] = stream
	if stream {
		out["stream_options"] = map[string]any{"include_usage": true}
	}
	return out
}

// chatRequestToResponses translates a Chat Completions request into a
// Responses request for responses-only upstreams.
func chatRequestToResponses(req map[string]any, upstreamModel string) map[string]any {
	out := map[string]any{"model": upstreamModel}
	input := []any{}
	for _, raw := range asSlice(req["messages"]) {
		message := asMap(raw)
		role := asString(message["role"])
		switch role {
		case "system", "developer", "user":
			content := chatContentToResponses(message["content"], role)
			if s, ok := content.(string); ok {
				input = append(input, map[string]any{"role": role, "content": s})
			} else {
				input = append(input, map[string]any{"type": "message", "role": role, "content": content})
			}
		case "assistant":
			content := chatContentToResponses(message["content"], "assistant")
			if text, ok := content.(string); ok && text != "" {
				input = append(input, map[string]any{"role": "assistant", "content": text})
			} else if parts, ok := content.([]any); ok && len(parts) > 0 {
				input = append(input, map[string]any{"type": "message", "role": "assistant", "content": parts})
			}
			for _, tcRaw := range asSlice(message["tool_calls"]) {
				call := asMap(tcRaw)
				fn := asMap(call["function"])
				input = append(input, map[string]any{
					"type": "function_call", "call_id": asString(call["id"]),
					"name": asString(fn["name"]), "arguments": asString(fn["arguments"]),
				})
			}
		case "tool":
			content := chatContentToResponses(message["content"], "tool")
			input = append(input, map[string]any{
				"type": "function_call_output", "call_id": asString(message["tool_call_id"]),
				"output": content,
			})
		}
	}
	out["input"] = input
	if toolsRaw, ok := req["tools"].([]any); ok {
		tools := []any{}
		for _, raw := range toolsRaw {
			if tool, ok := chatToolToResponses(asMap(raw)); ok {
				tools = append(tools, tool)
			}
		}
		if len(tools) > 0 {
			out["tools"] = tools
		}
	}
	if tc := chatToolChoiceToResponses(req["tool_choice"]); tc != nil {
		out["tool_choice"] = tc
	}
	if v, ok := req["max_completion_tokens"]; ok && v != nil {
		out["max_output_tokens"] = v
	} else if v, ok := req["max_tokens"]; ok && v != nil {
		out["max_output_tokens"] = v
	}
	for _, key := range []string{"temperature", "top_p", "parallel_tool_calls"} {
		if v, ok := req[key]; ok && v != nil {
			out[key] = v
		}
	}
	if text := chatResponseFormatToResponses(req["response_format"]); text != nil {
		out["text"] = text
	}
	out["stream"] = asBool(req["stream"])
	out["store"] = false
	return out
}

func chatUsageToResponses(v any) map[string]any {
	usage := asMap(v)
	prompt := asInt(usage["prompt_tokens"])
	completion := asInt(usage["completion_tokens"])
	total := asInt(usage["total_tokens"])
	if total == 0 {
		total = prompt + completion
	}
	cached := asInt(asMap(usage["prompt_tokens_details"])["cached_tokens"])
	reasoning := asInt(asMap(usage["completion_tokens_details"])["reasoning_tokens"])
	return map[string]any{
		"input_tokens": prompt, "output_tokens": completion, "total_tokens": total,
		"input_tokens_details":  map[string]any{"cached_tokens": cached, "cache_write_tokens": 0},
		"output_tokens_details": map[string]any{"reasoning_tokens": reasoning},
	}
}

func responsesUsageToChat(v any) map[string]any {
	usage := asMap(v)
	input := asInt(usage["input_tokens"])
	output := asInt(usage["output_tokens"])
	total := asInt(usage["total_tokens"])
	if total == 0 {
		total = input + output
	}
	cached := asInt(asMap(usage["input_tokens_details"])["cached_tokens"])
	reasoning := asInt(asMap(usage["output_tokens_details"])["reasoning_tokens"])
	return map[string]any{
		"prompt_tokens": input, "completion_tokens": output, "total_tokens": total,
		"prompt_tokens_details":     map[string]any{"cached_tokens": cached},
		"completion_tokens_details": map[string]any{"reasoning_tokens": reasoning},
	}
}

func chatCompletionToResponse(chat map[string]any, requestedModel string) map[string]any {
	now := time.Now().Unix()
	if created := asInt(chat["created"]); created != 0 {
		now = int64(created)
	}
	responseID := newID("resp_")
	model := requestedModel
	if m := asString(chat["model"]); m != "" {
		model = requestedModel
		_ = m
	}
	output := []any{}
	finishReason := ""
	if choices := asSlice(chat["choices"]); len(choices) > 0 {
		choice := asMap(choices[0])
		finishReason = asString(choice["finish_reason"])
		message := asMap(choice["message"])
		if reasoning := firstNonEmpty(asString(message["reasoning_content"]), asString(message["reasoning"])); reasoning != "" {
			output = append(output, map[string]any{
				"id": newID("rs_"), "type": "reasoning", "status": "completed",
				"summary": []any{map[string]any{"type": "summary_text", "text": reasoning}},
			})
		}
		content := asString(message["content"])
		toolCalls := asSlice(message["tool_calls"])
		if content != "" || len(toolCalls) == 0 {
			output = append(output, map[string]any{
				"id": newID("msg_"), "type": "message", "status": "completed", "role": "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": content, "annotations": []any{}, "logprobs": []any{}}},
			})
		}
		for _, raw := range toolCalls {
			call := asMap(raw)
			fn := asMap(call["function"])
			callID := asString(call["id"])
			if callID == "" {
				callID = newID("call_")
			}
			output = append(output, map[string]any{
				"id": newID("fc_"), "type": "function_call", "status": "completed",
				"call_id": callID, "name": asString(fn["name"]), "arguments": asString(fn["arguments"]),
			})
		}
	}
	status := "completed"
	var incomplete any
	switch finishReason {
	case "length":
		status = "incomplete"
		incomplete = map[string]any{"reason": "max_output_tokens"}
	case "content_filter":
		status = "incomplete"
		incomplete = map[string]any{"reason": "content_filter"}
	}
	return map[string]any{
		"id": responseID, "object": "response", "created_at": now, "status": status,
		"error": nil, "incomplete_details": incomplete, "instructions": nil,
		"max_output_tokens": nil, "model": model, "output": output,
		"parallel_tool_calls": true, "previous_response_id": nil,
		"reasoning": map[string]any{"effort": nil, "summary": nil}, "store": false,
		"temperature": nil, "text": map[string]any{"format": map[string]any{"type": "text"}},
		"tool_choice": "auto", "tools": []any{}, "top_p": nil, "truncation": "disabled",
		"usage": chatUsageToResponses(chat["usage"]), "user": nil, "metadata": map[string]any{},
	}
}

func responseToChatCompletion(resp map[string]any, requestedModel string) map[string]any {
	content := ""
	reasoning := ""
	toolCalls := []any{}
	for _, raw := range asSlice(resp["output"]) {
		item := asMap(raw)
		switch asString(item["type"]) {
		case "message":
			for _, partRaw := range asSlice(item["content"]) {
				part := asMap(partRaw)
				switch asString(part["type"]) {
				case "output_text", "text":
					content += asString(part["text"])
				case "refusal":
					content += asString(part["refusal"])
				}
			}
		case "reasoning":
			for _, partRaw := range asSlice(item["summary"]) {
				part := asMap(partRaw)
				reasoning += asString(part["text"])
			}
		case "function_call":
			toolCalls = append(toolCalls, map[string]any{
				"id": asString(item["call_id"]), "type": "function",
				"function": map[string]any{"name": asString(item["name"]), "arguments": asString(item["arguments"])},
			})
		}
	}
	message := map[string]any{"role": "assistant", "content": content}
	if reasoning != "" {
		message["reasoning_content"] = reasoning
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
		if content == "" {
			message["content"] = nil
		}
	}
	finishReason := "stop"
	status := asString(resp["status"])
	if status == "incomplete" {
		switch asString(asMap(resp["incomplete_details"])["reason"]) {
		case "max_output_tokens":
			finishReason = "length"
		case "content_filter":
			finishReason = "content_filter"
		}
	} else if len(toolCalls) > 0 {
		finishReason = "tool_calls"
	}
	created := asInt(resp["created_at"])
	if created == 0 {
		created = int(time.Now().Unix())
	}
	id := asString(resp["id"])
	if id == "" {
		id = newID("resp_")
	}
	return map[string]any{
		"id": "chatcmpl-" + strings.TrimPrefix(id, "resp_"), "object": "chat.completion",
		"created": created, "model": requestedModel,
		"choices": []any{map[string]any{
			"index": 0, "message": message, "logprobs": nil, "finish_reason": finishReason,
		}},
		"usage": responsesUsageToChat(resp["usage"]),
	}
}

func responseSkeleton(id string, created int64, model string, status string) map[string]any {
	return map[string]any{
		"id": id, "object": "response", "created_at": created, "status": status,
		"error": nil, "incomplete_details": nil, "instructions": nil,
		"max_output_tokens": nil, "model": model, "output": []any{},
		"parallel_tool_calls": true, "previous_response_id": nil,
		"reasoning": map[string]any{"effort": nil, "summary": nil}, "store": false,
		"temperature": nil, "text": map[string]any{"format": map[string]any{"type": "text"}},
		"tool_choice": "auto", "tools": []any{}, "top_p": nil, "truncation": "disabled",
		"usage": nil, "user": nil, "metadata": map[string]any{},
	}
}

// translateResponsesSSEToChatSSE turns an upstream Responses event stream into
// Chat Completions chunks for a caller that asked for streaming chat.
func translateResponsesSSEToChatSSE(w http.ResponseWriter, flusher http.Flusher, r interface{ Read([]byte) (int, error) }, requestedModel string) error {
	state := struct {
		id          string
		created     int64
		started     bool
		toolIndexes map[string]int
		nextTool    int
		hadTools    bool
		done        bool
	}{toolIndexes: map[string]int{}}
	writeChunk := func(delta map[string]any, finish any, usage any) error {
		payload := map[string]any{
			"id": state.id, "object": "chat.completion.chunk", "created": state.created,
			"model": requestedModel, "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		}
		if usage != nil {
			payload["usage"] = usage
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	ensureStart := func() error {
		if state.started {
			return nil
		}
		state.started = true
		return writeChunk(map[string]any{"role": "assistant"}, nil, nil)
	}
	var finalResp map[string]any
	err := readSSE(r, func(event sseEvent) error {
		data := strings.TrimSpace(string(event.Data))
		if data == "" || data == "[DONE]" {
			return nil
		}
		var payload map[string]any
		if json.Unmarshal([]byte(data), &payload) != nil {
			return nil
		}
		kind := asString(payload["type"])
		if kind == "" {
			kind = event.Name
		}
		switch kind {
		case "response.created", "response.in_progress":
			response := asMap(payload["response"])
			if id := asString(response["id"]); id != "" {
				state.id = id
			}
			if created := asInt(response["created_at"]); created != 0 {
				state.created = int64(created)
			}
			if state.id == "" {
				state.id = newID("resp_")
			}
			if state.created == 0 {
				state.created = time.Now().Unix()
			}
		case "response.output_text.delta":
			if err := ensureStart(); err != nil {
				return err
			}
			if delta := asString(payload["delta"]); delta != "" {
				return writeChunk(map[string]any{"content": delta}, nil, nil)
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if err := ensureStart(); err != nil {
				return err
			}
			if delta := asString(payload["delta"]); delta != "" {
				return writeChunk(map[string]any{"reasoning_content": delta}, nil, nil)
			}
		case "response.output_item.added":
			item := asMap(payload["item"])
			if asString(item["type"]) == "function_call" {
				if err := ensureStart(); err != nil {
					return err
				}
				index := state.nextTool
				state.nextTool++
				state.hadTools = true
				itemID := asString(item["id"])
				callID := asString(item["call_id"])
				if callID == "" {
					callID = itemID
				}
				state.toolIndexes[itemID] = index
				state.toolIndexes[callID] = index
				return writeChunk(map[string]any{"tool_calls": []any{map[string]any{
					"index": index, "id": callID, "type": "function",
					"function": map[string]any{"name": asString(item["name"]), "arguments": ""},
				}}}, nil, nil)
			}
		case "response.function_call_arguments.delta":
			if err := ensureStart(); err != nil {
				return err
			}
			itemID := asString(payload["item_id"])
			index, ok := state.toolIndexes[itemID]
			if !ok {
				if outputIndex, ok2 := payload["output_index"]; ok2 {
					index = asInt(outputIndex)
					state.toolIndexes[fmt.Sprint(index)] = index
					ok = true
				}
			}
			if !ok {
				return nil
			}
			return writeChunk(map[string]any{"tool_calls": []any{map[string]any{
				"index": index, "function": map[string]any{"arguments": asString(payload["delta"])},
			}}}, nil, nil)
		case "response.completed", "response.incomplete", "response.failed":
			response := asMap(payload["response"])
			if id := asString(response["id"]); id != "" {
				state.id = id
			}
			if created := asInt(response["created_at"]); created != 0 {
				state.created = int64(created)
			}
			finalResp = response
			finishReason := "stop"
			if kind == "response.incomplete" {
				switch asString(asMap(response["incomplete_details"])["reason"]) {
				case "max_output_tokens":
					finishReason = "length"
				case "content_filter":
					finishReason = "content_filter"
				}
			} else if state.hadTools {
				finishReason = "tool_calls"
			}
			if err := ensureStart(); err != nil {
				return err
			}
			var usage any
			if u := response["usage"]; u != nil {
				usage = responsesUsageToChat(u)
			}
			if err := writeChunk(map[string]any{}, finishReason, usage); err != nil {
				return err
			}
			if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
				return err
			}
			if flusher != nil {
				flusher.Flush()
			}
			state.done = true
		case "error":
			if err := ensureStart(); err != nil {
				return err
			}
			payload := map[string]any{"error": payload}
			data, _ := json.Marshal(payload)
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return err
			}
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			state.done = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !state.done && state.id != "" {
		finishReason := "stop"
		if state.hadTools {
			finishReason = "tool_calls"
		}
		var usage any
		if finalResp != nil && finalResp["usage"] != nil {
			usage = responsesUsageToChat(finalResp["usage"])
		}
		if err := ensureStart(); err != nil {
			return err
		}
		if err := writeChunk(map[string]any{}, finishReason, usage); err != nil {
			return err
		}
		if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	return nil
}

type chatStreamTool struct {
	itemID      string
	callID      string
	name        string
	outputIndex int
	args        strings.Builder
	added       bool
	done        bool
}

// translateChatSSEToResponsesSSE turns upstream Chat Completions chunks into
// the Responses event stream that Codex and the ChatGPT desktop agent consume.
func translateChatSSEToResponsesSSE(w http.ResponseWriter, flusher http.Flusher, r interface{ Read([]byte) (int, error) }, requestedModel string) error {
	responseID := newID("resp_")
	createdAt := time.Now().Unix()
	model := requestedModel
	seq := 0
	emit := func(event string, payload map[string]any) error {
		payload["type"] = event
		payload["sequence_number"] = seq
		seq++
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	response := responseSkeleton(responseID, createdAt, model, "in_progress")
	if err := emit("response.created", map[string]any{"response": response}); err != nil {
		return err
	}

	items := []map[string]any{}
	itemOrder := []int{}
	message := struct {
		itemID      string
		outputIndex int
		added       bool
		done        bool
		text        strings.Builder
	}{}
	reasoning := struct {
		itemID      string
		outputIndex int
		added       bool
		done        bool
		text        strings.Builder
	}{}
	tools := map[int]*chatStreamTool{}
	toolOrder := []int{}
	finishReason := ""
	usageRaw := any(nil)

	ensureMessage := func() error {
		if message.added {
			return nil
		}
		message.itemID = newID("msg_")
		message.outputIndex = len(items)
		item := map[string]any{
			"id": message.itemID, "type": "message", "role": "assistant", "status": "in_progress", "content": []any{},
		}
		items = append(items, item)
		itemOrder = append(itemOrder, message.outputIndex)
		message.added = true
		if err := emit("response.output_item.added", map[string]any{"output_index": message.outputIndex, "item": item}); err != nil {
			return err
		}
		return emit("response.content_part.added", map[string]any{
			"item_id": message.itemID, "output_index": message.outputIndex, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}, "logprobs": []any{}},
		})
	}
	ensureReasoning := func() error {
		if reasoning.added {
			return nil
		}
		reasoning.itemID = newID("rs_")
		reasoning.outputIndex = len(items)
		item := map[string]any{
			"id": reasoning.itemID, "type": "reasoning", "status": "in_progress", "summary": []any{},
		}
		items = append(items, item)
		itemOrder = append(itemOrder, reasoning.outputIndex)
		reasoning.added = true
		return emit("response.output_item.added", map[string]any{"output_index": reasoning.outputIndex, "item": item})
	}
	ensureTool := func(index int, id, name, argsDelta string) (*chatStreamTool, error) {
		tool, ok := tools[index]
		if !ok {
			callID := id
			if callID == "" {
				callID = newID("call_")
			}
			tool = &chatStreamTool{itemID: newID("fc_"), callID: callID, name: name, outputIndex: len(items)}
			tools[index] = tool
			toolOrder = append(toolOrder, index)
		}
		if id != "" && tool.callID == "" {
			tool.callID = id
		}
		if name != "" && tool.name == "" {
			tool.name = name
		} else if name != "" && name != tool.name {
			tool.name += name
		}
		if !tool.added && (tool.name != "" || argsDelta != "") {
			tool.added = true
			item := map[string]any{
				"id": tool.itemID, "type": "function_call", "status": "in_progress",
				"call_id": tool.callID, "name": tool.name, "arguments": "",
			}
			items = append(items, item)
			itemOrder = append(itemOrder, tool.outputIndex)
			if err := emit("response.output_item.added", map[string]any{"output_index": tool.outputIndex, "item": item}); err != nil {
				return tool, err
			}
		}
		if argsDelta != "" {
			tool.args.WriteString(argsDelta)
			if err := emit("response.function_call_arguments.delta", map[string]any{
				"item_id": tool.itemID, "output_index": tool.outputIndex, "delta": argsDelta,
			}); err != nil {
				return tool, err
			}
		}
		return tool, nil
	}

	finalizeItems := func() error {
		// Emit done events in output order so clients that only track
		// output_item.done still receive every item.
		_ = itemOrder
		if message.added && !message.done {
			message.done = true
			index := message.outputIndex
			item := items[index]
			text := message.text.String()
			item["status"] = "completed"
			item["content"] = []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}, "logprobs": []any{}}}
			if err := emit("response.output_text.done", map[string]any{
				"item_id": message.itemID, "output_index": index, "content_index": 0, "text": text, "logprobs": []any{},
			}); err != nil {
				return err
			}
			if err := emit("response.content_part.done", map[string]any{
				"item_id": message.itemID, "output_index": index, "content_index": 0,
				"part": map[string]any{"type": "output_text", "text": text, "annotations": []any{}, "logprobs": []any{}},
			}); err != nil {
				return err
			}
			if err := emit("response.output_item.done", map[string]any{"output_index": index, "item": item}); err != nil {
				return err
			}
		}
		if reasoning.added && !reasoning.done {
			reasoning.done = true
			index := reasoning.outputIndex
			item := items[index]
			text := reasoning.text.String()
			item["status"] = "completed"
			item["summary"] = []any{map[string]any{"type": "summary_text", "text": text}}
			if err := emit("response.reasoning_summary_text.done", map[string]any{
				"item_id": reasoning.itemID, "output_index": index, "summary_index": 0, "text": text,
			}); err != nil {
				return err
			}
			if err := emit("response.output_item.done", map[string]any{"output_index": index, "item": item}); err != nil {
				return err
			}
		}
		for _, idx := range toolOrder {
			tool := tools[idx]
			if !tool.added || tool.done {
				continue
			}
			tool.done = true
			item := items[tool.outputIndex]
			args := tool.args.String()
			item["status"] = "completed"
			item["name"] = tool.name
			item["arguments"] = args
			if err := emit("response.function_call_arguments.done", map[string]any{
				"item_id": tool.itemID, "output_index": tool.outputIndex, "arguments": args,
			}); err != nil {
				return err
			}
			if err := emit("response.output_item.done", map[string]any{"output_index": tool.outputIndex, "item": item}); err != nil {
				return err
			}
		}
		return nil
	}

	err := readSSE(r, func(event sseEvent) error {
		data := strings.TrimSpace(string(event.Data))
		if data == "" || data == "[DONE]" {
			return nil
		}
		var chunk map[string]any
		if json.Unmarshal([]byte(data), &chunk) != nil {
			return nil
		}
		if errObj := asMap(chunk["error"]); len(errObj) > 0 {
			response["status"] = "failed"
			response["error"] = map[string]any{"code": asString(errObj["code"]), "message": asString(errObj["message"])}
			return emit("response.failed", map[string]any{"response": response})
		}
		if id := asString(chunk["id"]); id != "" && strings.HasPrefix(id, "chatcmpl-") {
			// Keep our response id stable; only use the upstream id for logs.
		}
		if m := asString(chunk["model"]); m != "" {
			model = m
			response["model"] = model
		}
		if created := asInt(chunk["created"]); created != 0 {
			createdAt = int64(created)
			response["created_at"] = createdAt
		}
		if usage := chunk["usage"]; usage != nil {
			if u := asMap(usage); len(u) > 0 {
				usageRaw = usage
			}
		}
		for _, rawChoice := range asSlice(chunk["choices"]) {
			choice := asMap(rawChoice)
			if fr := asString(choice["finish_reason"]); fr != "" {
				finishReason = fr
			}
			delta := asMap(choice["delta"])
			if reasoningDelta := firstNonEmpty(asString(delta["reasoning_content"]), asString(delta["reasoning"])); reasoningDelta != "" {
				if err := ensureReasoning(); err != nil {
					return err
				}
				reasoning.text.WriteString(reasoningDelta)
				if err := emit("response.reasoning_summary_text.delta", map[string]any{
					"item_id": reasoning.itemID, "output_index": reasoning.outputIndex, "summary_index": 0, "delta": reasoningDelta,
				}); err != nil {
					return err
				}
			}
			if content := asString(delta["content"]); content != "" {
				if err := ensureMessage(); err != nil {
					return err
				}
				message.text.WriteString(content)
				if err := emit("response.output_text.delta", map[string]any{
					"item_id": message.itemID, "output_index": message.outputIndex, "content_index": 0, "delta": content, "logprobs": []any{},
				}); err != nil {
					return err
				}
			}
			for _, tcRaw := range asSlice(delta["tool_calls"]) {
				tc := asMap(tcRaw)
				index := asInt(tc["index"])
				fn := asMap(tc["function"])
				if _, err := ensureTool(index, asString(tc["id"]), asString(fn["name"]), asString(fn["arguments"])); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := finalizeItems(); err != nil {
		return err
	}
	status := "completed"
	var incomplete any
	switch finishReason {
	case "length":
		status = "incomplete"
		incomplete = map[string]any{"reason": "max_output_tokens"}
	case "content_filter":
		status = "incomplete"
		incomplete = map[string]any{"reason": "content_filter"}
	}
	output := make([]any, 0, len(items))
	for _, item := range items {
		output = append(output, item)
	}
	response["status"] = status
	response["incomplete_details"] = incomplete
	response["output"] = output
	response["model"] = model
	response["created_at"] = createdAt
	if usageRaw != nil {
		response["usage"] = chatUsageToResponses(usageRaw)
	} else {
		response["usage"] = chatUsageToResponses(nil)
	}
	eventName := "response.completed"
	if status == "incomplete" {
		eventName = "response.incomplete"
	}
	return emit(eventName, map[string]any{"response": response})
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
