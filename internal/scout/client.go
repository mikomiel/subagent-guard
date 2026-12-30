package scout

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/mikomiel/subagent-guard/internal/config"
)

const (
	maxResponseBytes   = 4 << 20
	anthropicMaxTokens = 4096
	anthropicVersion   = "2023-06-01"
)

// ToolCall represents a single model-requested tool invocation.
type ToolCall struct {
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Args jsontext.Value `json:"args"`
}

// Message is the persisted, provider-neutral transcript message format.
type Message struct {
	Role             string     `json:"role"`
	Text             string     `json:"text,omitempty"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	ToolName         string     `json:"tool_name,omitempty"`
	IsError          bool       `json:"is_error,omitempty"`
}

// Usage records token counters returned by one LLM API response.
type Usage struct {
	Input       int64 `json:"input"`
	Output      int64 `json:"output"`
	CacheRead   int64 `json:"cacheRead"`
	CacheWrite  int64 `json:"cacheWrite"`
	TotalTokens int64 `json:"totalTokens"`
}

// Completion holds one normalized LLM turn response.
type Completion struct {
	Text             string
	ReasoningContent string
	ToolCalls        []ToolCall
	Usage            Usage
}

// Client calls OpenAI-compatible or Anthropic-compatible LLM HTTP APIs without
// following redirects that could leak credentials.
type Client struct {
	role   config.RoleConfig
	apiKey string
	http   *http.Client
}

// NewClient constructs a hardened HTTP client that never follows redirects.
func NewClient(role config.RoleConfig, apiKey string, base *http.Client) *Client {
	hc := &http.Client{}
	if base != nil {
		*hc = *base
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Client{role: role, apiKey: apiKey, http: hc}
}

// Complete sends one conversation turn to the configured API family.
func (c *Client) Complete(ctx context.Context, systemPrompt string, messages []Message, specs []ToolSpec) (Completion, error) {
	switch c.role.APIFamily {
	case "openai":
		return c.completeOpenAI(ctx, systemPrompt, messages, specs)
	case "anthropic":
		return c.completeAnthropic(ctx, systemPrompt, messages, specs)
	default:
		return Completion{}, fmt.Errorf("unsupported api_family %q", c.role.APIFamily)
	}
}

func openaiURL(base string) string {
	trimmed := strings.TrimRight(base, "/")
	if strings.HasSuffix(trimmed, "/chat/completions") {
		return trimmed
	}
	return trimmed + "/chat/completions"
}

func anthropicURL(base string) string {
	trimmed := strings.TrimRight(base, "/")
	if strings.HasSuffix(trimmed, "/messages") {
		return trimmed
	}
	if strings.HasSuffix(trimmed, "/v1") {
		return trimmed + "/messages"
	}
	return trimmed + "/v1/messages"
}

func (c *Client) doPost(ctx context.Context, endpoint string, headers map[string]string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("upstream redirect refused (HTTP %d)", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if len(data) > maxResponseBytes {
		return nil, fmt.Errorf("upstream response exceeds %d bytes", maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := sanitizeUTF8(strings.TrimSpace(string(data)))
		if c.apiKey != "" {
			msg = strings.ReplaceAll(msg, c.apiKey, "[redacted]")
		}
		snippet := capToolUTF8(msg, 256)
		return nil, fmt.Errorf("upstream HTTP %d: %s", resp.StatusCode, snippet)
	}
	return data, nil
}

func (c *Client) completeOpenAI(ctx context.Context, systemPrompt string, messages []Message, specs []ToolSpec) (Completion, error) {
	type oaFuncCall struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	type oaToolCall struct {
		ID       string     `json:"id"`
		Type     string     `json:"type"`
		Function oaFuncCall `json:"function"`
	}
	type oaMsg struct {
		Role             string       `json:"role"`
		Content          string       `json:"content,omitempty"`
		ReasoningContent string       `json:"reasoning_content,omitempty"`
		ToolCallID       string       `json:"tool_call_id,omitempty"`
		ToolCalls        []oaToolCall `json:"tool_calls,omitempty"`
	}
	type oaToolDef struct {
		Type     string         `json:"type"`
		Function map[string]any `json:"function"`
	}
	type oaReq struct {
		Model           string      `json:"model"`
		Messages        []oaMsg     `json:"messages"`
		Tools           []oaToolDef `json:"tools,omitempty"`
		ReasoningEffort string      `json:"reasoning_effort,omitempty"`
	}

	oaMsgs := make([]oaMsg, 0, len(messages)+1)
	if systemPrompt != "" {
		oaMsgs = append(oaMsgs, oaMsg{Role: "system", Content: systemPrompt})
	}
	for _, m := range messages {
		switch m.Role {
		case "user":
			oaMsgs = append(oaMsgs, oaMsg{Role: "user", Content: m.Text})
		case "assistant":
			calls := make([]oaToolCall, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				argStr := strings.TrimSpace(string(tc.Args))
				if argStr == "" {
					argStr = "{}"
				}
				calls = append(calls, oaToolCall{
					ID:       tc.ID,
					Type:     "function",
					Function: oaFuncCall{Name: tc.Name, Arguments: argStr},
				})
			}
			oaMsgs = append(oaMsgs, oaMsg{
				Role:             "assistant",
				Content:          m.Text,
				ReasoningContent: m.ReasoningContent,
				ToolCalls:        calls,
			})
		case "tool":
			oaMsgs = append(oaMsgs, oaMsg{Role: "tool", ToolCallID: m.ToolCallID, Content: m.Text})
		}
	}

	tools := make([]oaToolDef, 0, len(specs))
	for _, s := range specs {
		tools = append(tools, oaToolDef{
			Type: "function",
			Function: map[string]any{
				"name":        s.Name,
				"description": s.Description,
				"parameters":  s.Schema,
			},
		})
	}

	payload, err := jsonv2.Marshal(oaReq{
		Model:           c.role.Model,
		Messages:        oaMsgs,
		Tools:           tools,
		ReasoningEffort: c.role.Effort,
	})
	if err != nil {
		return Completion{}, fmt.Errorf("encode openai request: %w", err)
	}

	headers := map[string]string{}
	if c.apiKey != "" {
		headers["Authorization"] = "Bearer " + c.apiKey
	}
	raw, err := c.doPost(ctx, openaiURL(c.role.BaseURL), headers, payload)
	if err != nil {
		return Completion{}, err
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content          string       `json:"content"`
				ReasoningContent string       `json:"reasoning_content"`
				ToolCalls        []oaToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens        int64 `json:"prompt_tokens"`
			CompletionTokens    int64 `json:"completion_tokens"`
			TotalTokens         int64 `json:"total_tokens"`
			PromptTokensDetails struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := jsonv2.Unmarshal(raw, &parsed); err != nil {
		return Completion{}, fmt.Errorf("decode openai response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return Completion{}, errors.New("openai response contained no choices")
	}

	msg := parsed.Choices[0].Message
	calls := make([]ToolCall, 0, len(msg.ToolCalls))
	for _, tc := range msg.ToolCalls {
		args := strings.TrimSpace(tc.Function.Arguments)
		if args == "" {
			args = "{}"
		}
		calls = append(calls, ToolCall{
			ID:   tc.ID,
			Name: tc.Function.Name,
			Args: jsontext.Value(args),
		})
	}
	total := parsed.Usage.TotalTokens
	if total == 0 {
		total = parsed.Usage.PromptTokens + parsed.Usage.CompletionTokens
	}
	return Completion{
		Text:             msg.Content,
		ReasoningContent: msg.ReasoningContent,
		ToolCalls:        calls,
		Usage: Usage{
			Input:       parsed.Usage.PromptTokens,
			Output:      parsed.Usage.CompletionTokens,
			CacheRead:   parsed.Usage.PromptTokensDetails.CachedTokens,
			TotalTokens: total,
		},
	}, nil
}

func (c *Client) completeAnthropic(ctx context.Context, systemPrompt string, messages []Message, specs []ToolSpec) (Completion, error) {
	type anBlock struct {
		Type      string         `json:"type"`
		Text      string         `json:"text,omitempty"`
		ID        string         `json:"id,omitempty"`
		Name      string         `json:"name,omitempty"`
		Input     jsontext.Value `json:"input,omitempty"`
		ToolUseID string         `json:"tool_use_id,omitempty"`
		Content   string         `json:"content,omitempty"`
		IsError   bool           `json:"is_error,omitempty"`
	}
	type anMsg struct {
		Role    string    `json:"role"`
		Content []anBlock `json:"content"`
	}
	type anToolDef struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		InputSchema map[string]any `json:"input_schema"`
	}
	type anReq struct {
		Model     string      `json:"model"`
		MaxTokens int         `json:"max_tokens"`
		System    string      `json:"system,omitempty"`
		Messages  []anMsg     `json:"messages"`
		Tools     []anToolDef `json:"tools,omitempty"`
	}

	anMsgs := make([]anMsg, 0, len(messages))
	for _, m := range messages {
		switch m.Role {
		case "user":
			blk := anBlock{Type: "text", Text: m.Text}
			if len(anMsgs) > 0 && anMsgs[len(anMsgs)-1].Role == "user" {
				anMsgs[len(anMsgs)-1].Content = append(anMsgs[len(anMsgs)-1].Content, blk)
			} else {
				anMsgs = append(anMsgs, anMsg{
					Role:    "user",
					Content: []anBlock{blk},
				})
			}
		case "assistant":
			blocks := make([]anBlock, 0, len(m.ToolCalls)+1)
			if m.Text != "" {
				blocks = append(blocks, anBlock{Type: "text", Text: m.Text})
			}
			for _, tc := range m.ToolCalls {
				in := bytes.TrimSpace(tc.Args)
				if len(in) == 0 {
					in = []byte("{}")
				}
				blocks = append(blocks, anBlock{
					Type:  "tool_use",
					ID:    tc.ID,
					Name:  tc.Name,
					Input: jsontext.Value(in),
				})
			}
			if len(blocks) > 0 {
				anMsgs = append(anMsgs, anMsg{Role: "assistant", Content: blocks})
			}
		case "tool":
			blk := anBlock{
				Type:      "tool_result",
				ToolUseID: m.ToolCallID,
				Content:   m.Text,
				IsError:   m.IsError,
			}
			if len(anMsgs) > 0 && anMsgs[len(anMsgs)-1].Role == "user" &&
				len(anMsgs[len(anMsgs)-1].Content) > 0 && anMsgs[len(anMsgs)-1].Content[0].Type == "tool_result" {
				anMsgs[len(anMsgs)-1].Content = append(anMsgs[len(anMsgs)-1].Content, blk)
			} else {
				anMsgs = append(anMsgs, anMsg{Role: "user", Content: []anBlock{blk}})
			}
		}
	}

	tools := make([]anToolDef, 0, len(specs))
	for _, s := range specs {
		tools = append(tools, anToolDef{
			Name:        s.Name,
			Description: s.Description,
			InputSchema: s.Schema,
		})
	}

	payload, err := jsonv2.Marshal(anReq{
		Model:     c.role.Model,
		MaxTokens: anthropicMaxTokens,
		System:    systemPrompt,
		Messages:  anMsgs,
		Tools:     tools,
	})
	if err != nil {
		return Completion{}, fmt.Errorf("encode anthropic request: %w", err)
	}

	headers := map[string]string{
		"anthropic-version": anthropicVersion,
	}
	if c.apiKey != "" {
		headers["x-api-key"] = c.apiKey
	}
	raw, err := c.doPost(ctx, anthropicURL(c.role.BaseURL), headers, payload)
	if err != nil {
		return Completion{}, err
	}

	var parsed struct {
		Content []anBlock `json:"content"`
		Usage   struct {
			InputTokens              int64 `json:"input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := jsonv2.Unmarshal(raw, &parsed); err != nil {
		return Completion{}, fmt.Errorf("decode anthropic response: %w", err)
	}

	textParts := make([]string, 0)
	calls := make([]ToolCall, 0)
	for _, blk := range parsed.Content {
		switch blk.Type {
		case "text":
			if blk.Text != "" {
				textParts = append(textParts, blk.Text)
			}
		case "tool_use":
			in := bytes.TrimSpace(blk.Input)
			if len(in) == 0 {
				in = []byte("{}")
			}
			calls = append(calls, ToolCall{
				ID:   blk.ID,
				Name: blk.Name,
				Args: jsontext.Value(in),
			})
		}
	}

	return Completion{
		Text:      strings.Join(textParts, "\n"),
		ToolCalls: calls,
		Usage: Usage{
			Input:       parsed.Usage.InputTokens,
			Output:      parsed.Usage.OutputTokens,
			CacheRead:   parsed.Usage.CacheReadInputTokens,
			CacheWrite:  parsed.Usage.CacheCreationInputTokens,
			TotalTokens: parsed.Usage.InputTokens + parsed.Usage.OutputTokens,
		},
	}, nil
}
