package llamacpp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/llm"
	"github.com/semay-cli/minig-v0/internal/textutil"
	"github.com/semay-cli/minig-v0/internal/tlsconf"
)

const (
	MaxMessages        = 64
	MaxMessageBytes    = 32 * 1024
	MaxPromptBytes     = 64 * 1024
	MaxOutputTokens    = 8192
	DefaultOutputToken = 1024
	MaxResponseBytes   = 1 << 20
	MaxMetadataBytes   = 64 * 1024
	MaxStreamLineBytes = 64 * 1024
	MaxStreamToolCalls = 64
)

// Client communicates with a llama.cpp OpenAI-compatible HTTP server.
type Client struct {
	baseURL     string
	apiKey      string
	allowRemote bool
	http        *http.Client
	// timeout bounds health and token calls. A chat call gets timeout plus a
	// per-token allowance, because a non-streamed reply arrives only when the
	// whole generation is done.
	timeout time.Duration
}

// StreamChunk represents a single incremental update from an SSE stream.
type StreamChunk struct {
	Content   string
	Reasoning string
}

// perTokenAllowance is the extra deadline per requested output token.
const perTokenAllowance = 60 * time.Millisecond

func (c *Client) chatDeadline(maxTokens int) time.Duration {
	return c.timeout + time.Duration(maxTokens)*perTokenAllowance
}

// NewClient constructs a bounded HTTP client for llama-server without authentication.
func NewClient(rawURL string, timeout time.Duration, allowRemote bool) (*Client, error) {
	return NewClientWithAuth(rawURL, "", timeout, allowRemote)
}

// NewClientWithAuth constructs a bounded HTTP client for llama-server with an optional API key/token.
func NewClientWithAuth(rawURL, apiKey string, timeout time.Duration, allowRemote bool) (*Client, error) {
	if timeout <= 0 {
		return nil, errors.New("request timeout must be greater than zero")
	}
	baseURL, err := normalizeBaseURL(rawURL, allowRemote)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DisableCompression:     true,
		DialContext:            (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxConnsPerHost:        4,
		MaxIdleConns:           8,
		MaxIdleConnsPerHost:    4,
		IdleConnTimeout:        30 * time.Second,
		TLSHandshakeTimeout:    2 * time.Second,
		ExpectContinueTimeout:  time.Second,
		MaxResponseHeaderBytes: 16 * 1024,
	}
	// LLAMA_CPP_TLS_* (or MINIG_TLS_*) for an https llama.cpp server.
	if err := tlsconf.Apply(transport, tlsconf.Llama); err != nil {
		return nil, err
	}
	return &Client{
		baseURL:     baseURL,
		apiKey:      strings.TrimSpace(apiKey),
		allowRemote: allowRemote,
		timeout:     timeout,
		http: &http.Client{
			Transport: transport,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// Close releases idle HTTP connections.
func (c *Client) Close() {
	if c != nil && c.http != nil {
		c.http.CloseIdleConnections()
	}
}

// CheckHealth verifies that llama-server is reachable and ready via /health or /props.
func (c *Client) CheckHealth(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	// Try /health first
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/health", nil)
	if err != nil {
		return fmt.Errorf("create health request: %w", err)
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err == nil {
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4*1024))
		if resp.StatusCode == http.StatusOK {
			return nil
		}
		if resp.StatusCode != http.StatusNotFound {
			return fmt.Errorf("llama.cpp health endpoint returned %s", resp.Status)
		}
	}

	// Fallback to /props (llama-server slot introspection)
	propsReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/props", nil)
	if err != nil {
		return fmt.Errorf("create props request: %w", err)
	}
	if c.apiKey != "" {
		propsReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	propsResp, err := c.http.Do(propsReq)
	if err != nil {
		return fmt.Errorf("llama.cpp health/props check failed: %w", err)
	}
	defer propsResp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(propsResp.Body, 4*1024))
	if propsResp.StatusCode != http.StatusOK {
		return fmt.Errorf("llama.cpp props endpoint returned %s", propsResp.Status)
	}
	return nil
}

// CountTokens queries llama.cpp's /v1/chat/completions/input_tokens endpoint and
// falls back to local estimation if the server build does not expose that route.
func (c *Client) CountTokens(ctx context.Context, model string, messages []llm.Message, tools []llm.ToolSpec) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if strings.TrimSpace(model) == "" {
		return 0, errors.New("model must not be empty")
	}
	wireMsgs, err := toWireMessages(messages)
	if err != nil {
		return 0, err
	}
	wireTools, err := toWireTools(tools)
	if err != nil {
		return 0, err
	}

	payload := struct {
		Model    string        `json:"model"`
		Messages []wireMessage `json:"messages"`
		Tools    []wireTool    `json:"tools,omitempty"`
	}{
		Model:    model,
		Messages: wireMsgs,
		Tools:    wireTools,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("encode token count request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/chat/completions/input_tokens", bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("create token count request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("token count request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, MaxMetadataBytes+1))
	if err != nil {
		return 0, fmt.Errorf("read token count response: %w", err)
	}
	if len(respBody) > MaxMetadataBytes {
		return 0, fmt.Errorf("token count response exceeds %d bytes", MaxMetadataBytes)
	}

	// Graceful fallback if an older llama.cpp binary does not implement /input_tokens.
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return estimatePromptTokens(messages, tools), nil
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("token count endpoint returned %s: %s", resp.Status, extractErrorMessage(respBody))
	}

	var decoded struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(respBody, &decoded); err != nil {
		return 0, fmt.Errorf("decode token count response: %w", err)
	}
	if decoded.InputTokens < 0 {
		return 0, errors.New("llama.cpp returned a negative token count")
	}
	return decoded.InputTokens, nil
}

type chatRequestOpts struct {
	stream        bool
	quietThinking bool
	includeUsage  bool
}

// Chat executes a non-streaming completion against /v1/chat/completions.
func (c *Client) Chat(ctx context.Context, input llm.ChatRequest) (llm.ChatResponse, error) {
	maxTokens, err := validateChatInput(input)
	if err != nil {
		return llm.ChatResponse{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.chatDeadline(maxTokens))
	defer cancel()

	return c.complete(ctx, input, maxTokens, chatRequestOpts{
		stream:        false,
		quietThinking: true,
	})
}

// ChatStream executes a streaming SSE completion against /v1/chat/completions.
// onChunk is called for each content or reasoning delta; returning a non-nil
// error aborts the stream.
func (c *Client) ChatStream(
	ctx context.Context,
	input llm.ChatRequest,
	onChunk func(StreamChunk) error,
) (llm.ChatResponse, error) {
	maxTokens, err := validateChatInput(input)
	if err != nil {
		return llm.ChatResponse{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.chatDeadline(maxTokens))
	defer cancel()

	return c.completeStream(ctx, input, maxTokens, chatRequestOpts{
		stream:        true,
		quietThinking: true,
		includeUsage:  true,
	}, onChunk)
}

func validateChatInput(input llm.ChatRequest) (int, error) {
	if strings.TrimSpace(input.Model) == "" {
		return 0, errors.New("model must not be empty")
	}
	maxTokens := input.MaxTokens
	if maxTokens == 0 {
		maxTokens = DefaultOutputToken
	}
	if maxTokens < 1 || maxTokens > MaxOutputTokens {
		return 0, fmt.Errorf("max tokens must be between 1 and %d", MaxOutputTokens)
	}
	if input.Temperature < 0 || input.Temperature > 2 {
		return 0, errors.New("temperature must be between 0 and 2")
	}
	return maxTokens, nil
}

func (c *Client) buildChatHTTPRequest(ctx context.Context, input llm.ChatRequest, maxTokens int, opts chatRequestOpts) (*http.Request, error) {
	wireMsgs, err := toWireMessages(input.Messages)
	if err != nil {
		return nil, err
	}
	wireTools, err := toWireTools(input.Tools)
	if err != nil {
		return nil, err
	}

	requestPayload := map[string]any{
		"model":       input.Model,
		"messages":    wireMsgs,
		"tools":       wireTools,
		"max_tokens":  maxTokens,
		"temperature": input.Temperature,
		"stream":      opts.stream,
	}
	if opts.stream && opts.includeUsage {
		requestPayload["stream_options"] = map[string]any{"include_usage": true}
	}
	if len(wireTools) > 0 {
		requestPayload["tool_choice"] = "auto"
	}
	if len(input.ResponseFormat) > 0 {
		requestPayload["response_format"] = input.ResponseFormat
	}
	// Small local models spend the whole token budget in a thinking trace and
	// never emit the tool call or the JSON plan. Ask the template to skip it.
	if opts.quietThinking {
		requestPayload["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
	}

	body, err := json.Marshal(requestPayload)
	if err != nil {
		return nil, fmt.Errorf("encode chat request: %w", err)
	}

	targetURL := c.baseURL
	if strings.TrimSpace(input.BaseURL) != "" {
		normalized, err := normalizeBaseURL(input.BaseURL, c.allowRemote)
		if err != nil {
			return nil, fmt.Errorf("invalid request base URL: %w", err)
		}
		targetURL = normalized
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create chat request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if opts.stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}

	targetKey := c.apiKey
	if strings.TrimSpace(input.APIKey) != "" {
		targetKey = strings.TrimSpace(input.APIKey)
	}
	if targetKey != "" {
		req.Header.Set("Authorization", "Bearer "+targetKey)
	}
	return req, nil
}

func (c *Client) complete(ctx context.Context, input llm.ChatRequest, maxTokens int, opts chatRequestOpts) (llm.ChatResponse, error) {
	req, err := c.buildChatHTTPRequest(ctx, input, maxTokens, opts)
	if err != nil {
		return llm.ChatResponse{}, err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return llm.ChatResponse{}, fmt.Errorf("llama.cpp chat request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return llm.ChatResponse{}, fmt.Errorf("read chat response: %w", err)
	}
	if len(respBody) > MaxResponseBytes {
		return llm.ChatResponse{}, fmt.Errorf("chat response exceeds %d bytes", MaxResponseBytes)
	}
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusBadRequest {
			msg := strings.ToLower(extractErrorMessage(respBody) + " " + string(respBody))
			if opts.quietThinking && (strings.Contains(msg, "chat_template") || strings.Contains(msg, "enable_thinking")) {
				opts.quietThinking = false
				return c.complete(ctx, input, maxTokens, opts)
			}
			if len(input.ResponseFormat) > 0 {
				input.ResponseFormat = nil
				return c.complete(ctx, input, maxTokens, opts)
			}
		}
		return llm.ChatResponse{}, fmt.Errorf("chat endpoint returned %s: %s", resp.Status, extractErrorMessage(respBody))
	}

	var decoded struct {
		Choices []struct {
			Message struct {
				Content          string         `json:"content"`
				ReasoningContent string         `json:"reasoning_content"`
				ToolCalls        []wireToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(respBody, &decoded); err != nil {
		return llm.ChatResponse{}, fmt.Errorf("decode chat response: %w", err)
	}
	if len(decoded.Choices) == 0 {
		return llm.ChatResponse{}, errors.New("llama.cpp chat response contained no choices")
	}

	choice := decoded.Choices[0]
	toolCalls := make([]llm.ToolCall, 0, len(choice.Message.ToolCalls))
	for i, tc := range choice.Message.ToolCalls {
		name := strings.TrimSpace(tc.Function.Name)
		if name == "" {
			return llm.ChatResponse{}, fmt.Errorf("tool call %d missing function name", i)
		}
		rawArgs := strings.TrimSpace(tc.Function.Arguments)
		if rawArgs == "" {
			rawArgs = "{}"
		}
		if !json.Valid([]byte(rawArgs)) {
			return llm.ChatResponse{}, fmt.Errorf("%w: tool call %q has invalid JSON arguments", llm.ErrMalformedToolCall, name)
		}
		id := strings.TrimSpace(tc.ID)
		if id == "" {
			id = fmt.Sprintf("call_%d", i+1)
		}
		toolCalls = append(toolCalls, llm.ToolCall{
			ID:        id,
			Name:      name,
			Arguments: json.RawMessage(rawArgs),
		})
	}

	return finalizeChatResponse(
		input,
		choice.Message.Content,
		choice.Message.ReasoningContent,
		toolCalls,
		choice.FinishReason,
		decoded.Usage.PromptTokens,
		decoded.Usage.CompletionTokens,
	), nil
}

func (c *Client) completeStream(
	ctx context.Context,
	input llm.ChatRequest,
	maxTokens int,
	opts chatRequestOpts,
	onChunk func(StreamChunk) error,
) (llm.ChatResponse, error) {
	req, err := c.buildChatHTTPRequest(ctx, input, maxTokens, opts)
	if err != nil {
		return llm.ChatResponse{}, err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return llm.ChatResponse{}, fmt.Errorf("llama.cpp stream request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, MaxMetadataBytes+1))
		if resp.StatusCode == http.StatusBadRequest {
			msg := strings.ToLower(extractErrorMessage(errBody) + " " + string(errBody))
			if opts.quietThinking && (strings.Contains(msg, "chat_template") || strings.Contains(msg, "enable_thinking")) {
				opts.quietThinking = false
				return c.completeStream(ctx, input, maxTokens, opts, onChunk)
			}
			if opts.includeUsage && strings.Contains(msg, "stream_options") {
				opts.includeUsage = false
				return c.completeStream(ctx, input, maxTokens, opts, onChunk)
			}
			if len(input.ResponseFormat) > 0 {
				input.ResponseFormat = nil
				return c.completeStream(ctx, input, maxTokens, opts, onChunk)
			}
		}
		return llm.ChatResponse{}, fmt.Errorf("chat stream endpoint returned %s: %s", resp.Status, extractErrorMessage(errBody))
	}

	return c.readSSEStream(resp.Body, input, onChunk)
}

type sseChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

func (c *Client) readSSEStream(
	body io.Reader,
	input llm.ChatRequest,
	onChunk func(StreamChunk) error,
) (llm.ChatResponse, error) {
	limited := &io.LimitedReader{R: body, N: MaxResponseBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 0, 4096), MaxStreamLineBytes)

	var (
		contentBuf   strings.Builder
		reasoningBuf strings.Builder
		finishReason string
		promptTokens int
		compTokens   int
	)

	type partialToolCall struct {
		id   string
		name string
		args strings.Builder
	}
	var toolBuilders []*partialToolCall

	for scanner.Scan() {
		if limited.N == 0 {
			return llm.ChatResponse{}, fmt.Errorf("chat stream exceeds %d bytes", MaxResponseBytes)
		}

		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}

		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			break
		}

		var chunk sseChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return llm.ChatResponse{}, fmt.Errorf("decode stream chunk: %w", err)
		}

		if chunk.Usage != nil {
			promptTokens = chunk.Usage.PromptTokens
			compTokens = chunk.Usage.CompletionTokens
		}
		if len(chunk.Choices) == 0 {
			continue
		}

		ch := chunk.Choices[0]
		if ch.FinishReason != "" {
			finishReason = ch.FinishReason
		}

		delta := ch.Delta
		if delta.Content != "" {
			contentBuf.WriteString(delta.Content)
		}
		if delta.ReasoningContent != "" {
			reasoningBuf.WriteString(delta.ReasoningContent)
		}
		if (delta.Content != "" || delta.ReasoningContent != "") && onChunk != nil {
			if err := onChunk(StreamChunk{
				Content:   delta.Content,
				Reasoning: delta.ReasoningContent,
			}); err != nil {
				return llm.ChatResponse{}, err
			}
		}

		for _, tc := range delta.ToolCalls {
			if tc.Index < 0 || tc.Index >= MaxStreamToolCalls {
				return llm.ChatResponse{}, fmt.Errorf("invalid streamed tool call index %d", tc.Index)
			}
			for len(toolBuilders) <= tc.Index {
				toolBuilders = append(toolBuilders, &partialToolCall{})
			}
			b := toolBuilders[tc.Index]
			if tc.ID != "" {
				b.id = tc.ID
			}
			if tc.Function.Name != "" {
				b.name += tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				b.args.WriteString(tc.Function.Arguments)
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return llm.ChatResponse{}, fmt.Errorf("read chat stream: %w", err)
	}
	if limited.N == 0 {
		return llm.ChatResponse{}, fmt.Errorf("chat stream exceeds %d bytes", MaxResponseBytes)
	}

	toolCalls := make([]llm.ToolCall, 0, len(toolBuilders))
	for i, b := range toolBuilders {
		name := strings.TrimSpace(b.name)
		if name == "" {
			return llm.ChatResponse{}, fmt.Errorf("tool call %d missing function name", i)
		}
		rawArgs := strings.TrimSpace(b.args.String())
		if rawArgs == "" {
			rawArgs = "{}"
		}
		if !json.Valid([]byte(rawArgs)) {
			return llm.ChatResponse{}, fmt.Errorf("%w: tool call %q has invalid JSON arguments", llm.ErrMalformedToolCall, name)
		}
		id := strings.TrimSpace(b.id)
		if id == "" {
			id = fmt.Sprintf("call_%d", i+1)
		}
		toolCalls = append(toolCalls, llm.ToolCall{
			ID:        id,
			Name:      name,
			Arguments: json.RawMessage(rawArgs),
		})
	}

	return finalizeChatResponse(
		input,
		contentBuf.String(),
		reasoningBuf.String(),
		toolCalls,
		finishReason,
		promptTokens,
		compTokens,
	), nil
}

func finalizeChatResponse(
	input llm.ChatRequest,
	rawContent string,
	rawReasoning string,
	toolCalls []llm.ToolCall,
	finishReason string,
	promptTokens int,
	completionTokens int,
) llm.ChatResponse {
	cleanContent, inlineThought := textutil.StripThink(rawContent)
	reasoning := strings.TrimSpace(rawReasoning)
	if inlineThought != "" {
		if reasoning != "" {
			reasoning += "\n" + inlineThought
		} else {
			reasoning = inlineThought
		}
	}

	// Some local models print tool calls as text instead of native tool_calls.
	// Parse that text even when this turn was not given a schema, so the agent
	// can rebind the named tool instead of treating the markup as the answer.
	if len(toolCalls) == 0 {
		if fallbackContent, fallbackCalls := parseFallbackToolCalls(cleanContent); len(fallbackCalls) > 0 {
			cleanContent = fallbackContent
			toolCalls = fallbackCalls
		} else if fallbackContent, fallbackCalls := parseFallbackToolCalls(reasoning); len(fallbackCalls) > 0 {
			reasoning = fallbackContent
			toolCalls = fallbackCalls
		}
	}

	if promptTokens == 0 {
		promptTokens = estimatePromptTokens(input.Messages, input.Tools)
	}
	if completionTokens == 0 {
		completionTokens = textutil.EstimateTokens(rawContent)
	}

	return llm.ChatResponse{
		Content:          cleanContent,
		Reasoning:        reasoning,
		ToolCalls:        toolCalls,
		FinishReason:     finishReason,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
	}
}

// XML / JSON fallback patterns for non-native llama.cpp tool calling
var (
	toolCallXMLRegex   = regexp.MustCompile(`(?s)<tool_call>\s*(.*?)\s*</tool_call>`)
	jsonCodeBlockRegex = regexp.MustCompile("(?s)```(?:json)?\\s*(\\{.*?\\}|\\[.*?\\])\\s*```")
)

// parseFallbackToolCalls extracts structured tool calls from conversational content.
func parseFallbackToolCalls(content string) (string, []llm.ToolCall) {
	var calls []llm.ToolCall

	// 1. Try <tool_call> ... </tool_call> XML tags
	if matches := toolCallXMLRegex.FindAllStringSubmatchIndex(content, -1); len(matches) > 0 {
		cleaned := content
		offset := 0
		for idx, m := range matches {
			fullStart, fullEnd := m[0]-offset, m[1]-offset
			groupStart, groupEnd := m[2]-offset, m[3]-offset
			rawJSON := cleaned[groupStart:groupEnd]

			var callItem struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal([]byte(rawJSON), &callItem); err == nil && callItem.Name != "" {
				args := callItem.Arguments
				if len(args) == 0 {
					args = json.RawMessage("{}")
				}
				calls = append(calls, llm.ToolCall{
					ID:        fmt.Sprintf("fallback_call_%d", idx+1),
					Name:      callItem.Name,
					Arguments: args,
				})
				cleaned = cleaned[:fullStart] + cleaned[fullEnd:]
				offset += (fullEnd - fullStart)
			}
		}
		if len(calls) > 0 {
			return strings.TrimSpace(cleaned), calls
		}
	}

	// 2. Try markdown fenced code blocks with {"name": ..., "arguments": ...} or [{"name": ...}]
	if matches := jsonCodeBlockRegex.FindAllStringSubmatchIndex(content, -1); len(matches) > 0 {
		cleaned := content
		offset := 0
		for idx, m := range matches {
			fullStart, fullEnd := m[0]-offset, m[1]-offset
			groupStart, groupEnd := m[2]-offset, m[3]-offset
			rawJSON := cleaned[groupStart:groupEnd]

			var single struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal([]byte(rawJSON), &single); err == nil && single.Name != "" {
				args := single.Arguments
				if len(args) == 0 {
					args = json.RawMessage("{}")
				}
				calls = append(calls, llm.ToolCall{
					ID:        fmt.Sprintf("fallback_call_%d", idx+1),
					Name:      single.Name,
					Arguments: args,
				})
				cleaned = cleaned[:fullStart] + cleaned[fullEnd:]
				offset += (fullEnd - fullStart)
				continue
			}

			var list []struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal([]byte(rawJSON), &list); err == nil && len(list) > 0 && list[0].Name != "" {
				for j, item := range list {
					args := item.Arguments
					if len(args) == 0 {
						args = json.RawMessage("{}")
					}
					calls = append(calls, llm.ToolCall{
						ID:        fmt.Sprintf("fallback_call_%d_%d", idx+1, j+1),
						Name:      item.Name,
						Arguments: args,
					})
				}
				cleaned = cleaned[:fullStart] + cleaned[fullEnd:]
				offset += (fullEnd - fullStart)
			}
		}
		if len(calls) > 0 {
			return strings.TrimSpace(cleaned), calls
		}
	}

	if looseContent, looseCalls := parseCallStyleToolCalls(content); len(looseCalls) > 0 {
		return looseContent, looseCalls
	}
	return content, nil
}

// quoteSentinel matches the quote tokens some chat templates leak into text,
// for example <|“|> and <|”|>.
var quoteSentinel = regexp.MustCompile(`<\|["“”'‘’«»]\|>`)

// callStyleTool matches call:web_fetch{url:<|“|>http://...}<|”|> and the same
// shape inside broken <|tool_call> wrappers.
var callStyleTool = regexp.MustCompile(`call:([A-Za-z_][\w]*)\{([^{}]*)\}`)

var looseJSONKey = regexp.MustCompile(`([{,]\s*)([A-Za-z_][\w]*)(\s*:)`)

func parseCallStyleToolCalls(content string) (string, []llm.ToolCall) {
	matches := callStyleTool.FindAllStringSubmatchIndex(content, -1)
	if len(matches) == 0 {
		return content, nil
	}
	var calls []llm.ToolCall
	seen := map[string]struct{}{}
	for _, m := range matches {
		name := content[m[2]:m[3]]
		args := looseCallArgs(content[m[4]:m[5]])
		key := name + "\x00" + string(args)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		calls = append(calls, llm.ToolCall{
			ID:        fmt.Sprintf("fallback_call_%d", len(calls)+1),
			Name:      name,
			Arguments: args,
		})
	}
	if len(calls) == 0 {
		return content, nil
	}
	cleaned := callStyleTool.ReplaceAllString(content, "")
	cleaned = strings.ReplaceAll(cleaned, "<|tool_call|>", "")
	cleaned = strings.ReplaceAll(cleaned, "<|tool_call>", "")
	cleaned = strings.ReplaceAll(cleaned, "<tool_call|>", "")
	cleaned = strings.ReplaceAll(cleaned, "<tool_call>", "")
	cleaned = strings.ReplaceAll(cleaned, "</tool_call>", "")
	return strings.TrimSpace(cleaned), calls
}

func looseCallArgs(body string) json.RawMessage {
	body = strings.TrimSpace(quoteSentinel.ReplaceAllString(body, `"`))
	if body == "" {
		return json.RawMessage(`{}`)
	}
	if json.Valid([]byte(body)) && strings.HasPrefix(body, "{") {
		return json.RawMessage(body)
	}
	wrapped := "{" + body + "}"
	quoted := looseJSONKey.ReplaceAllString(wrapped, `${1}"${2}"${3}`)
	if json.Valid([]byte(quoted)) {
		return json.RawMessage(quoted)
	}
	return json.RawMessage(`{}`)
}

type wireTool struct {
	Type     string           `json:"type"`
	Function wireToolFunction `json:"function"`
}

type wireToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type wireToolCall struct {
	ID       string               `json:"id"`
	Type     string               `json:"type"`
	Function wireToolCallFunction `json:"function"`
}

type wireToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	Name       string         `json:"name,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
}

func toWireMessages(messages []llm.Message) ([]wireMessage, error) {
	if len(messages) == 0 || len(messages) > MaxMessages {
		return nil, fmt.Errorf("messages must contain between 1 and %d items", MaxMessages)
	}
	totalBytes := 0
	out := make([]wireMessage, 0, len(messages))

	for _, msg := range messages {
		switch msg.Role {
		case llm.RoleSystem, llm.RoleUser, llm.RoleAssistant, llm.RoleTool:
		default:
			return nil, fmt.Errorf("unsupported message role %q", msg.Role)
		}

		if len(msg.Content) > MaxMessageBytes {
			return nil, fmt.Errorf("message content exceeds %d bytes", MaxMessageBytes)
		}
		if strings.TrimSpace(msg.Content) == "" && len(msg.ToolCalls) == 0 {
			return nil, errors.New("message must contain non-empty content or tool calls")
		}
		if msg.Role == llm.RoleTool && strings.TrimSpace(msg.ToolCallID) == "" {
			return nil, errors.New("tool message requires tool_call_id")
		}

		totalBytes += len(msg.Content)
		wm := wireMessage{
			Role:       string(msg.Role),
			Content:    msg.Content,
			Name:       msg.Name,
			ToolCallID: msg.ToolCallID,
		}
		if len(msg.ToolCalls) > 0 {
			wm.ToolCalls = make([]wireToolCall, 0, len(msg.ToolCalls))
			for _, tc := range msg.ToolCalls {
				args := "{}"
				if len(tc.Arguments) > 0 {
					args = string(tc.Arguments)
				}
				totalBytes += len(tc.Name) + len(args)
				wm.ToolCalls = append(wm.ToolCalls, wireToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: wireToolCallFunction{
						Name:      tc.Name,
						Arguments: args,
					},
				})
			}
		}
		if totalBytes > MaxPromptBytes {
			return nil, fmt.Errorf("total prompt payload exceeds %d bytes", MaxPromptBytes)
		}
		out = append(out, wm)
	}
	return out, nil
}

func toWireTools(tools []llm.ToolSpec) ([]wireTool, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	out := make([]wireTool, 0, len(tools))
	for _, t := range tools {
		if strings.TrimSpace(t.Name) == "" {
			return nil, errors.New("tool spec name must not be empty")
		}
		params := t.Parameters
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		} else if !json.Valid(params) {
			return nil, fmt.Errorf("tool %q has invalid parameter schema JSON", t.Name)
		}
		out = append(out, wireTool{
			Type: "function",
			Function: wireToolFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  params,
			},
		})
	}
	return out, nil
}

func estimatePromptTokens(messages []llm.Message, tools []llm.ToolSpec) int {
	total := 0
	for _, m := range messages {
		total += textutil.EstimateTokens(m.Content) + 4
		for _, tc := range m.ToolCalls {
			total += textutil.EstimateTokens(tc.Name) + textutil.EstimateTokens(string(tc.Arguments))
		}
	}
	for _, t := range tools {
		total += textutil.EstimateTokens(t.Name) + textutil.EstimateTokens(t.Description) + textutil.EstimateTokens(string(t.Parameters))
	}
	return total
}

func extractErrorMessage(body []byte) string {
	var decoded struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &decoded); err == nil && decoded.Error.Message != "" {
		return decoded.Error.Message
	}
	msg := strings.TrimSpace(string(body))
	if len(msg) > 512 {
		msg = msg[:512] + "..."
	}
	if msg == "" {
		return "empty response body"
	}
	return msg
}

func normalizeBaseURL(raw string, allowRemote bool) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("parse llama URL: %w", err)
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("llama URL must be http/https with a host and no credentials, query, or fragment")
	}
	if !allowRemote {
		host := parsed.Hostname()
		if !strings.EqualFold(host, "localhost") {
			ip := net.ParseIP(host)
			if ip == nil || !ip.IsLoopback() {
				return "", errors.New("llama URL must use localhost or a loopback IP unless allowRemote is true")
			}
		}
	}
	if port := parsed.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("llama URL has invalid port %q", port)
		}
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return strings.TrimRight(parsed.String(), "/"), nil
}
