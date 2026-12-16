package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

const maxRequestBody = 128 << 20

// Server is the local OpenAI-compatible gateway.
type Server struct {
	config    Config
	mu        sync.RWMutex
	selection Selection
}

// NewServer builds a gateway handler from a loaded config.
func NewServer(config Config) *Server {
	if config.Client == nil {
		config.Client = &http.Client{}
	}
	if config.Routes == nil {
		config.Routes = map[string]Route{}
	}
	return &Server{config: config, selection: LoadSelection(config.SelectionPath)}
}

func (server *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := normalizePath(r.URL.Path)
	switch {
	case r.Method == http.MethodGet && (path == "/health" || path == "/v1/health"):
		server.handleHealth(w)
	case r.Method == http.MethodGet && (path == "/models" || path == "/v1/models"):
		server.handleModels(w)
	case r.Method == http.MethodPost && (path == "/responses" || path == "/v1/responses"):
		server.handleResponses(w, r)
	case r.Method == http.MethodPost && (path == "/chat/completions" || path == "/v1/chat/completions"):
		server.handleChatCompletions(w, r)
	case r.Method == http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
	case path == "/" || path == "":
		server.handleHealth(w)
	default:
		writeGatewayError(w, http.StatusNotFound, "not_found", "unknown gateway route "+r.URL.Path)
	}
}

func normalizePath(path string) string {
	if path == "" {
		return "/"
	}
	for strings.Contains(path, "/v1/v1/") {
		path = strings.ReplaceAll(path, "/v1/v1/", "/v1/")
	}
	return path
}

func (server *Server) handleHealth(w http.ResponseWriter) {
	names := make([]string, 0, len(server.config.Routes))
	for name := range server.config.Routes {
		names = append(names, name)
	}
	effective := server.effectiveConfig()
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok", "provider": effective.DefaultRoute, "model": effective.DefaultModel,
		"routes": names, "object": "gateway.health",
	})
}

func (server *Server) handleModels(w http.ResponseWriter) {
	data := []any{}
	seen := map[string]bool{}
	add := func(id, owner string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		data = append(data, map[string]any{"id": id, "object": "model", "owned_by": owner})
	}
	effective := server.effectiveConfig()
	add(effective.DefaultModel, "unreal-agent")
	for name, route := range effective.Routes {
		if route.Model != "" {
			add(name+":"+route.Model, name)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (server *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(r)
	if err != nil {
		writeError(w, err)
		return
	}
	fields, decoded, err := decodeBody(body)
	if err != nil {
		writeGatewayError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	incomingModel := asString(decoded["model"])
	if reply, ok := server.lastUserModelCommand(decoded); ok {
		server.writeTextReply(w, "responses", reply, asBool(decoded["stream"]), incomingModel)
		return
	}
	route, upstreamModel, err := server.effectiveConfig().Resolve(incomingModel)
	if err != nil {
		writeError(w, err)
		return
	}
	stream := asBool(decoded["stream"])
	switch route.Wire {
	case "", "responses":
		rewritten, err := replaceModel(fields, upstreamModel)
		if err != nil {
			writeGatewayError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		server.forward(w, r, route, "/responses", rewritten, stream)
	case "chat":
		chatReq := responsesRequestToChat(decoded, upstreamModel)
		out, err := json.Marshal(chatReq)
		if err != nil {
			writeGatewayError(w, http.StatusInternalServerError, "encode_error", err.Error())
			return
		}
		if stream {
			resp, err := server.doUpstream(r.Context(), route, "/chat/completions", out, true)
			if err != nil {
				writeGatewayError(w, http.StatusBadGateway, "upstream_error", err.Error())
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				relayError(w, resp)
				return
			}
			writeSSEHeaders(w)
			flusher, _ := w.(http.Flusher)
			if err := translateChatSSEToResponsesSSE(w, flusher, resp.Body, upstreamModel); err != nil {
				return
			}
			return
		}
		resp, err := server.doUpstream(r.Context(), route, "/chat/completions", out, false)
		if err != nil {
			writeGatewayError(w, http.StatusBadGateway, "upstream_error", err.Error())
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			relayError(w, resp)
			return
		}
		respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxRequestBody))
		if err != nil {
			writeGatewayError(w, http.StatusBadGateway, "upstream_error", err.Error())
			return
		}
		var chat map[string]any
		if err := json.Unmarshal(respBody, &chat); err != nil {
			writeGatewayError(w, http.StatusBadGateway, "upstream_error", "upstream returned invalid JSON: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, chatCompletionToResponse(chat, upstreamModel))
	default:
		writeGatewayError(w, http.StatusInternalServerError, "unsupported_wire", "route "+route.Name+" has unsupported wire "+route.Wire)
	}
}

func (server *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(r)
	if err != nil {
		writeError(w, err)
		return
	}
	fields, decoded, err := decodeBody(body)
	if err != nil {
		writeGatewayError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	incomingModel := asString(decoded["model"])
	if reply, ok := server.lastUserModelCommand(decoded); ok {
		server.writeTextReply(w, "chat", reply, asBool(decoded["stream"]), incomingModel)
		return
	}
	route, upstreamModel, err := server.effectiveConfig().Resolve(incomingModel)
	if err != nil {
		writeError(w, err)
		return
	}
	stream := asBool(decoded["stream"])
	switch route.Wire {
	case "", "chat":
		rewritten, err := replaceModel(fields, upstreamModel)
		if err != nil {
			writeGatewayError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		server.forward(w, r, route, "/chat/completions", rewritten, stream)
	case "responses":
		responsesReq := chatRequestToResponses(decoded, upstreamModel)
		out, err := json.Marshal(responsesReq)
		if err != nil {
			writeGatewayError(w, http.StatusInternalServerError, "encode_error", err.Error())
			return
		}
		if stream {
			resp, err := server.doUpstream(r.Context(), route, "/responses", out, true)
			if err != nil {
				writeGatewayError(w, http.StatusBadGateway, "upstream_error", err.Error())
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				relayError(w, resp)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			if err := translateResponsesSSEToChatSSE(w, flusher, resp.Body, upstreamModel); err != nil {
				return
			}
			return
		}
		resp, err := server.doUpstream(r.Context(), route, "/responses", out, false)
		if err != nil {
			writeGatewayError(w, http.StatusBadGateway, "upstream_error", err.Error())
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			relayError(w, resp)
			return
		}
		respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxRequestBody))
		if err != nil {
			writeGatewayError(w, http.StatusBadGateway, "upstream_error", err.Error())
			return
		}
		var response map[string]any
		if err := json.Unmarshal(respBody, &response); err != nil {
			writeGatewayError(w, http.StatusBadGateway, "upstream_error", "upstream returned invalid JSON: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, responseToChatCompletion(response, upstreamModel))
	default:
		writeGatewayError(w, http.StatusInternalServerError, "unsupported_wire", "route "+route.Name+" has unsupported wire "+route.Wire)
	}
}

func (server *Server) forward(w http.ResponseWriter, r *http.Request, route Route, path string, body []byte, stream bool) {
	resp, err := server.doUpstream(r.Context(), route, path, body, stream)
	if err != nil {
		writeGatewayError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		relayError(w, resp)
		return
	}
	if contentType := resp.Header.Get("Content-Type"); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	} else if stream {
		w.Header().Set("Content-Type", "text/event-stream")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	if stream {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	_ = copyFlush(w, resp.Body, flusher)
}

func (server *Server) doUpstream(ctx context.Context, route Route, path string, body []byte, stream bool) (*http.Response, error) {
	url := strings.TrimRight(route.BaseURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if route.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+route.APIKey)
	}
	for name, value := range route.Headers {
		req.Header.Set(name, value)
	}
	return server.config.Client.Do(req)
}

func readBody(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil {
		return nil, &Error{Status: http.StatusBadRequest, Code: "read_error", Message: "read request body: " + err.Error()}
	}
	if len(data) > maxRequestBody {
		return nil, &Error{Status: http.StatusRequestEntityTooLarge, Code: "request_too_large", Message: "request body exceeds 128 MiB"}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, &Error{Status: http.StatusBadRequest, Code: "empty_body", Message: "request body is empty"}
	}
	return data, nil
}

func decodeBody(body []byte) (map[string]json.RawMessage, map[string]any, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, nil, fmt.Errorf("request must be a JSON object: %w", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, nil, err
	}
	return fields, decoded, nil
}

func replaceModel(fields map[string]json.RawMessage, model string) ([]byte, error) {
	replaced := make(map[string]json.RawMessage, len(fields))
	for key, value := range fields {
		replaced[key] = value
	}
	encoded, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	replaced["model"] = encoded
	return json.Marshal(replaced)
}

func relayError(w http.ResponseWriter, resp *http.Response) {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" || !strings.Contains(contentType, "json") {
		// Re-wrap non-JSON provider errors in the OpenAI error shape so clients
		// can still show a useful message.
		message := strings.TrimSpace(string(body))
		if message == "" {
			message = fmt.Sprintf("upstream returned status %d", resp.StatusCode)
		}
		writeGatewayError(w, resp.StatusCode, "upstream_error", message)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func writeSSEHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		writeGatewayError(w, http.StatusInternalServerError, "encode_error", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeGatewayError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, (&Error{Status: status, Code: code, Message: message}).openAI())
}

func writeError(w http.ResponseWriter, err error) {
	var gatewayErr *Error
	if errors.As(err, &gatewayErr) {
		writeJSON(w, gatewayErr.status(), gatewayErr.openAI())
		return
	}
	writeGatewayError(w, http.StatusInternalServerError, "internal_error", err.Error())
}
