package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testConfig(t *testing.T, baseURL, wire string) Config {
	t.Helper()
	return Config{
		Listen:       "127.0.0.1:0",
		DefaultRoute: "test",
		DefaultModel: "deepseek-flash",
		Routes: map[string]Route{
			"test": {Name: "test", BaseURL: baseURL, APIKey: "secret", Model: "deepseek-flash", Wire: wire},
		},
		ModelAliases: map[string]string{"alias": "test:deepseek-v4-pro"},
		Client:       &http.Client{},
	}
}

func TestResolveModelRouting(t *testing.T) {
	config := LoadConfig(func(name string) string {
		switch name {
		case "DEEPSEEK_API_KEY":
			return "sk-test"
		case "UNREAL_GATEWAY_PROVIDER":
			return "deepseek"
		case "UNREAL_GATEWAY_MODEL_MAP":
			return `{"alias":"deepseek:deepseek-v4-pro"}`
		}
		return ""
	}, t.TempDir())
	for _, test := range []struct {
		incoming string
		route    string
		model    string
	}{
		{"gpt-6.3-astra", "deepseek", "deepseek-flash"},
		{"gpt-6-astra", "deepseek", "deepseek-flash"},
		{"", "deepseek", "deepseek-flash"},
		{"deepseek-v4-pro", "deepseek", "deepseek-v4-pro"},
		{"openrouter:anthropic/claude-sonnet-4", "openrouter", "anthropic/claude-sonnet-4"},
	} {
		route, model, err := config.Resolve(test.incoming)
		if err != nil {
			t.Fatalf("%q: %v", test.incoming, err)
		}
		if route.Name != test.route || model != test.model {
			t.Errorf("%q = %s/%s, want %s/%s", test.incoming, route.Name, model, test.route, test.model)
		}
	}
	if route, model, err := config.Resolve("alias"); err != nil || route.Name != "deepseek" || model != "deepseek-v4-pro" {
		t.Fatalf("alias = %s/%s err=%v", route.Name, model, err)
	}
}

func TestResponsesPassthroughRewritesModelAndPreservesFields(t *testing.T) {
	var got map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("auth = %q", r.Header.Get("Authorization"))
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[]}}\n\n")
	}))
	defer upstream.Close()
	server := NewServer(testConfig(t, upstream.URL, "responses"))
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{
		"model":"gpt-6.3-astra","stream":true,
		"tools":[{"type":"custom","name":"apply_patch"}],
		"reasoning":{"effort":"high"}
	}`))
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "response.completed") {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if got["model"] != "deepseek-flash" {
		t.Errorf("model = %#v", got["model"])
	}
	if _, ok := got["tools"]; !ok {
		t.Error("tools field was dropped")
	}
	if _, ok := got["reasoning"]; !ok {
		t.Error("reasoning field was dropped")
	}
}

func TestChatCompletionsFromResponsesUpstream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] != "deepseek-flash" {
			t.Errorf("model = %#v", body["model"])
		}
		if _, ok := body["max_output_tokens"]; !ok {
			t.Errorf("max_output_tokens missing: %#v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","created_at":123,"status":"completed","model":"deepseek-flash","output":[{"id":"m1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}`)
	}))
	defer upstream.Close()
	server := NewServer(testConfig(t, upstream.URL, "responses"))
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"gpt-6-astra","stream":false,"max_tokens":50,
		"messages":[{"role":"system","content":"be nice"},{"role":"user","content":"hi"}]
	}`))
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	choice := asMap(asSlice(got["choices"])[0])
	message := asMap(choice["message"])
	if message["content"] != "hello" || choice["finish_reason"] != "stop" {
		t.Fatalf("unexpected chat completion: %s", recorder.Body.String())
	}
	if asInt(asMap(got["usage"])["prompt_tokens"]) != 10 {
		t.Fatalf("usage = %#v", got["usage"])
	}
}

func TestResponsesFromChatUpstreamWithToolCalls(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] != "deepseek-flash" {
			t.Errorf("model = %#v", body["model"])
		}
		messages := asSlice(body["messages"])
		if len(messages) != 2 {
			t.Errorf("messages = %#v", messages)
		}
		tools := asSlice(body["tools"])
		if len(tools) != 1 {
			t.Errorf("tools = %#v", tools)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","created":123,"model":"deepseek-flash","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"ls\"}"}}]}}],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`)
	}))
	defer upstream.Close()
	server := NewServer(testConfig(t, upstream.URL, "chat"))
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{
		"model":"gpt-6.3-astra","stream":false,"instructions":"system",
		"input":[{"role":"user","content":"list files"}],
		"tools":[{"type":"function","name":"Bash","description":"run","parameters":{"type":"object"}}]
	}`))
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["status"] != "completed" {
		t.Fatalf("status = %#v", got["status"])
	}
	output := asSlice(got["output"])
	if len(output) != 1 {
		t.Fatalf("output = %#v", output)
	}
	call := asMap(output[0])
	if call["type"] != "function_call" || call["name"] != "Bash" || call["arguments"] != `{"command":"ls"}` || call["call_id"] != "call_1" {
		t.Fatalf("call = %#v", call)
	}
	if asInt(asMap(got["usage"])["input_tokens"]) != 11 {
		t.Fatalf("usage = %#v", got["usage"])
	}
}

func TestStreamingChatFromResponsesUpstream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`event: response.created` + "\n" + `data: {"type":"response.created","response":{"id":"resp_1","created_at":123}}`,
			`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","delta":"hel"}`,
			`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","delta":"lo"}`,
			`event: response.completed` + "\n" + `data: {"type":"response.completed","response":{"id":"resp_1","created_at":123,"status":"completed","usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}}`,
		}, "\n\n")+"\n\n")
	}))
	defer upstream.Close()
	server := NewServer(testConfig(t, upstream.URL, "responses"))
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6-astra","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, request)
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK || !strings.Contains(body, `"content":"hel"`) || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("status=%d body=%s", recorder.Code, body)
	}
}

func TestStreamingResponsesFromChatUpstream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":123,"model":"deepseek-flash","choices":[{"index":0,"delta":{"role":"assistant","content":"hel"},"finish_reason":null}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":123,"model":"deepseek-flash","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":"}}]},"finish_reason":null}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":123,"model":"deepseek-flash","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":123,"model":"deepseek-flash","choices":[],"usage":{"prompt_tokens":9,"completion_tokens":4,"total_tokens":13}}`,
		}
		for _, chunk := range chunks {
			_, _ = io.WriteString(w, "data: "+chunk+"\n\n")
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	server := NewServer(testConfig(t, upstream.URL, "chat"))
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"input":"hi"}`))
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, request)
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, body)
	}
	for _, want := range []string{`"type":"response.created"`, `"type":"response.output_text.delta"`, `"type":"response.function_call_arguments.delta"`, `"type":"response.completed"`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s in %s", want, body)
		}
	}
	var completed map[string]any
	for _, event := range strings.Split(body, "\n\n") {
		lines := strings.Split(event, "\n")
		if len(lines) < 2 || !strings.HasPrefix(lines[1], "data: ") {
			continue
		}
		var payload map[string]any
		if json.Unmarshal([]byte(strings.TrimPrefix(lines[1], "data: ")), &payload) != nil {
			continue
		}
		if payload["type"] == "response.completed" {
			completed = asMap(payload["response"])
		}
	}
	if completed == nil {
		t.Fatalf("no completed response in %s", body)
	}
	output := asSlice(completed["output"])
	if len(output) != 2 {
		t.Fatalf("output = %#v", output)
	}
	if asMap(output[1])["type"] != "function_call" || asMap(output[1])["arguments"] != `{"command":"ls"}` {
		t.Fatalf("tool item = %#v", output[1])
	}
	if asInt(asMap(completed["usage"])["input_tokens"]) != 9 {
		t.Fatalf("usage = %#v", completed["usage"])
	}
}

func TestHealthAndModels(t *testing.T) {
	server := NewServer(testConfig(t, "http://example.test", "responses"))
	for _, path := range []string{"/health", "/v1/health"} {
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"status":"ok"`) {
			t.Fatalf("%s: status=%d body=%s", path, recorder.Code, recorder.Body.String())
		}
	}
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "deepseek-flash") {
		t.Fatalf("models: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}
