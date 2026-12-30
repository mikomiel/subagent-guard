package scout

import (
	"bufio"
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/mikomiel/subagent-guard/internal/config"
)

const (
	defaultSystemPrompt       = "You are a read-only code scout. Inspect the workspace using only the provided tools and return a concise, factual summary with exact file paths and line numbers."
	maxSessionBytes           = 8 << 20
	interruptedToolResultText = "error: tool execution interrupted before completion"
)

// ErrMaxTurnsExceeded indicates the scout reached role.MaxTurns without finishing.
var ErrMaxTurnsExceeded = errors.New("scout reached max_turns without completing")

// Request configures one in-process scout run.
type Request struct {
	Role         config.RoleConfig
	Workdir      string
	Prompt       string
	SessionPath  string
	APIKey       string
	EventWriter  io.Writer
	HTTPClient   *http.Client
	SystemPrompt string
}

// Run executes the read-only scout loop, emitting NDJSON events compatible
// with runner.StreamReducer and persisting conversation state to SessionPath.
func Run(ctx context.Context, req Request) (err error) {
	defer func() {
		if cause := recover(); cause != nil {
			err = fmt.Errorf("scout panic: %v (%s)", cause, firstStackLine(debug.Stack()))
		}
	}()

	if req.Role.Backend != "scout" {
		return fmt.Errorf("expected backend \"scout\", got %q", req.Role.Backend)
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return errors.New("prompt is required for scout backend")
	}

	tb, err := NewToolbox(req.Workdir, req.Role.Tools)
	if err != nil {
		return err
	}
	defer func() { _ = tb.Close() }()

	messages, err := loadSession(req.SessionPath)
	if err != nil {
		return err
	}
	messages = append(messages, Message{Role: "user", Text: req.Prompt})
	defer func() {
		if strings.TrimSpace(req.SessionPath) == "" || len(messages) == 0 {
			return
		}
		if serr := saveSessionAtomic(req.SessionPath, repairTranscript(messages)); serr != nil {
			if err != nil {
				err = fmt.Errorf("%w; save session: %v", err, serr)
			} else {
				err = serr
			}
		}
	}()

	maxTurns := req.Role.MaxTurns
	if maxTurns <= 0 {
		maxTurns = config.DefaultScoutMaxTurns
	}
	systemPrompt := req.SystemPrompt
	if systemPrompt == "" {
		systemPrompt = defaultSystemPrompt
	}

	client := NewClient(req.Role, req.APIKey, req.HTTPClient)
	specs := tb.Specs()

	for range maxTurns {
		if err := ctx.Err(); err != nil {
			return err
		}

		comp, cerr := client.Complete(ctx, systemPrompt, messages, specs)
		if cerr != nil {
			return cerr
		}

		emitMessageEnd(req.EventWriter, comp.Text, comp.Usage)
		messages = append(messages, Message{
			Role:             "assistant",
			Text:             comp.Text,
			ReasoningContent: comp.ReasoningContent,
			ToolCalls:        comp.ToolCalls,
		})

		if len(comp.ToolCalls) == 0 {
			return nil
		}

		for _, tc := range comp.ToolCalls {
			if err := ctx.Err(); err != nil {
				return err
			}
			emitToolStart(req.EventWriter, tc.Name)
			out, terr := tb.Execute(ctx, tc.Name, tc.Args)
			if terr != nil {
				messages = append(messages, Message{
					Role:       "tool",
					ToolCallID: tc.ID,
					ToolName:   tc.Name,
					Text:       "error: " + sanitizeUTF8(terr.Error()),
					IsError:    true,
				})
				continue
			}
			messages = append(messages, Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				Text:       out,
			})
		}
	}

	return ErrMaxTurnsExceeded
}

func emitToolStart(w io.Writer, toolName string) {
	if w == nil {
		return
	}
	ev := struct {
		Type     string `json:"type"`
		ToolName string `json:"toolName"`
	}{
		Type:     "tool_execution_start",
		ToolName: sanitizeUTF8(toolName),
	}
	if data, err := jsonv2.Marshal(ev); err == nil {
		_, _ = w.Write(append(data, '\n'))
	}
}

func emitMessageEnd(w io.Writer, text string, usage Usage) {
	if w == nil {
		return
	}
	type textBlock struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	content := make([]textBlock, 0, 1)
	if text != "" {
		content = append(content, textBlock{Type: "text", Text: sanitizeUTF8(text)})
	}
	ev := struct {
		Type    string `json:"type"`
		Message struct {
			Role    string      `json:"role"`
			Content []textBlock `json:"content"`
			Usage   Usage       `json:"usage"`
		} `json:"message"`
	}{
		Type: "message_end",
	}
	ev.Message.Role = "assistant"
	ev.Message.Content = content
	ev.Message.Usage = usage
	if data, err := jsonv2.Marshal(ev); err == nil {
		_, _ = w.Write(append(data, '\n'))
	}
}

func loadSession(sessionPath string) ([]Message, error) {
	if strings.TrimSpace(sessionPath) == "" {
		return nil, nil
	}
	f, err := os.Open(sessionPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open scout session: %w", err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxSessionBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read scout session: %w", err)
	}
	if len(data) > maxSessionBytes {
		return nil, fmt.Errorf("scout session exceeds %d bytes", maxSessionBytes)
	}

	var msgs []Message
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 4096), maxSessionBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var m Message
		if err := jsonv2.Unmarshal(line, &m); err != nil {
			return nil, fmt.Errorf("decode scout session: %w", err)
		}
		msgs = append(msgs, m)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan scout session: %w", err)
	}
	return repairTranscript(msgs), nil
}

// repairTranscript ensures every assistant tool_calls entry is immediately
// followed by matching tool responses and drops orphaned, duplicate, or
// unknown tool messages.
func repairTranscript(messages []Message) []Message {
	if len(messages) == 0 {
		return nil
	}
	out := make([]Message, 0, len(messages))
	for i := 0; i < len(messages); {
		m := messages[i]
		if m.Role == "tool" {
			i++
			continue
		}
		out = append(out, m)
		i++
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		answered := make([]bool, len(m.ToolCalls))
		for i < len(messages) && messages[i].Role == "tool" {
			tm := messages[i]
			i++
			for j, tc := range m.ToolCalls {
				if !answered[j] && tc.ID == tm.ToolCallID {
					answered[j] = true
					out = append(out, tm)
					break
				}
			}
		}
		for j, tc := range m.ToolCalls {
			if !answered[j] {
				out = append(out, Message{
					Role:       "tool",
					ToolCallID: tc.ID,
					ToolName:   tc.Name,
					Text:       interruptedToolResultText,
					IsError:    true,
				})
			}
		}
	}
	return out
}

func saveSessionAtomic(sessionPath string, messages []Message) error {
	if strings.TrimSpace(sessionPath) == "" {
		return nil
	}
	var buf bytes.Buffer
	for _, m := range messages {
		line, err := jsonv2.Marshal(m)
		if err != nil {
			return fmt.Errorf("encode scout session: %w", err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
		if buf.Len() > maxSessionBytes {
			return fmt.Errorf("scout session exceeds %d bytes", maxSessionBytes)
		}
	}

	dir := filepath.Dir(sessionPath)
	tmp, err := os.CreateTemp(dir, "session-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp session: %w", err)
	}
	tmpPath := tmp.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp session: %w", err)
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp session: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp session: %w", err)
	}
	if err := os.Rename(tmpPath, sessionPath); err != nil {
		return fmt.Errorf("rename temp session: %w", err)
	}
	keepTmp = true
	return nil
}

func firstStackLine(stack []byte) string {
	lines := strings.Split(strings.TrimSpace(string(stack)), "\n")
	if len(lines) == 0 {
		return ""
	}
	return sanitizeUTF8(lines[0])
}
