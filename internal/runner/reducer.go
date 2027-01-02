// Package runner supervises low-RAM background worker executions.
package runner

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	// DefaultMaxLineBytes caps the rolling NDJSON line buffer at 64 KiB.
	DefaultMaxLineBytes = 65536
	// DefaultMaxSpillBytes caps the optional raw NDJSON spill log at 16 MiB.
	DefaultMaxSpillBytes = 16 << 20
	// DefaultMaxOutputBytes caps retained FinalReply text at 64 KiB.
	DefaultMaxOutputBytes = 65536
)

// Usage records token counters parsed incrementally from worker NDJSON events.
type Usage struct {
	Input       int64 `json:"input"`
	Output      int64 `json:"output"`
	CacheRead   int64 `json:"cache_read"`
	CacheWrite  int64 `json:"cache_write"`
	TotalTokens int64 `json:"total_tokens"`
}

// Summary holds the constant-memory reduction of a worker output stream.
type Summary struct {
	Turns               int    `json:"turns"`
	LastTool            string `json:"last_tool"`
	Usage               Usage  `json:"usage"`
	FinalReply          string `json:"final_reply"`
	ReplyTruncated      bool   `json:"reply_truncated"`
	AssistantStopReason string `json:"assistant_stop_reason,omitempty"`
	AssistantError      string `json:"assistant_error,omitempty"`
	Lines               int64  `json:"lines"`
	Bytes               int64  `json:"bytes"`
	MalformedLines      int64  `json:"malformed_lines"`
	OversizedLines      int64  `json:"oversized_lines"`
	SpillBytes          int64  `json:"spill_bytes"`
	SpillTruncated      bool   `json:"spill_truncated"`
}

// ReducerOptions configures a StreamReducer.
type ReducerOptions struct {
	MaxLineBytes   int
	MaxOutputBytes int
	Spill          io.Writer
	MaxSpillBytes  int64
}

// StreamReducer incrementally reduces an NDJSON worker stdout stream in
// constant memory. It is safe for concurrent Summary reads while Write runs.
type StreamReducer struct {
	mu sync.Mutex

	maxLineBytes   int
	maxOutputBytes int
	spill          io.Writer
	maxSpillBytes  int64

	lineBuf       []byte
	dropping      bool
	plainBuf      []byte
	plainTrunc    bool
	sawAssistant  bool
	turnCounted   bool
	summary       Summary
	spillDisabled bool
}

// NewStreamReducer returns a bounded NDJSON stream reducer.
func NewStreamReducer(opts ReducerOptions) *StreamReducer {
	maxLine := opts.MaxLineBytes
	if maxLine <= 0 {
		maxLine = DefaultMaxLineBytes
	}
	maxOut := opts.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = DefaultMaxOutputBytes
	}
	maxSpill := opts.MaxSpillBytes
	if maxSpill <= 0 {
		maxSpill = DefaultMaxSpillBytes
	}
	return &StreamReducer{
		maxLineBytes:   maxLine,
		maxOutputBytes: maxOut,
		spill:          opts.Spill,
		maxSpillBytes:  maxSpill,
		lineBuf:        make([]byte, 0, min(maxLine, 4096)),
	}
}

// Write consumes bytes without failing the worker pipe or allocating past configured caps.
func (r *StreamReducer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.summary.Bytes += int64(len(p))
	r.writeSpillLocked(p)

	rest := p
	for len(rest) > 0 {
		nl := bytes.IndexByte(rest, '\n')
		if r.dropping {
			if nl < 0 {
				break
			}
			r.dropping = false
			r.summary.Lines++
			rest = rest[nl+1:]
			continue
		}

		chunk := rest
		hasNL := false
		if nl >= 0 {
			chunk = rest[:nl]
			hasNL = true
		}

		space := r.maxLineBytes - len(r.lineBuf)
		if len(chunk) > space {
			r.summary.OversizedLines++
			r.lineBuf = r.lineBuf[:0]
			if hasNL {
				r.summary.Lines++
				rest = rest[nl+1:]
				continue
			}
			r.dropping = true
			break
		}

		r.lineBuf = append(r.lineBuf, chunk...)
		if !hasNL {
			break
		}
		r.summary.Lines++
		r.processLineLocked(bytes.TrimSuffix(r.lineBuf, []byte("\r")))
		r.lineBuf = r.lineBuf[:0]
		rest = rest[nl+1:]
	}
	return len(p), nil
}

// Finish flushes any trailing line that did not end with a newline.
func (r *StreamReducer) Finish() {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.dropping && len(r.lineBuf) > 0 {
		r.summary.Lines++
		r.processLineLocked(bytes.TrimSuffix(r.lineBuf, []byte("\r")))
		r.lineBuf = r.lineBuf[:0]
	}
}

// Summary returns a snapshot of the reduced stream state.
func (r *StreamReducer) Summary() Summary {
	r.mu.Lock()
	defer r.mu.Unlock()

	s := r.summary
	s.LastTool = sanitizeUTF8(s.LastTool)
	if !r.sawAssistant && len(r.plainBuf) > 0 {
		reply, trunc := truncateUTF8(sanitizeUTF8(string(r.plainBuf)), r.maxOutputBytes)
		s.FinalReply = reply
		s.ReplyTruncated = r.plainTrunc || trunc
	} else if s.FinalReply != "" {
		reply, trunc := truncateUTF8(sanitizeUTF8(s.FinalReply), r.maxOutputBytes)
		s.FinalReply = reply
		s.ReplyTruncated = s.ReplyTruncated || trunc
	}
	return s
}

func (r *StreamReducer) writeSpillLocked(p []byte) {
	if r.spill == nil || r.spillDisabled || len(p) == 0 {
		return
	}
	remaining := r.maxSpillBytes - r.summary.SpillBytes
	if remaining <= 0 {
		r.summary.SpillTruncated = true
		r.spillDisabled = true
		return
	}
	chunk := p
	if int64(len(chunk)) > remaining {
		chunk = chunk[:remaining]
		r.summary.SpillTruncated = true
		r.spillDisabled = true
	}
	n, err := r.spill.Write(chunk)
	if n > 0 {
		r.summary.SpillBytes += int64(n)
	}
	if err != nil || n != len(chunk) {
		r.summary.SpillTruncated = true
		r.spillDisabled = true
	}
}

type rawUsage struct {
	Input           int64 `json:"input"`
	Output          int64 `json:"output"`
	CacheRead       int64 `json:"cacheRead"`
	CacheReadSnake  int64 `json:"cache_read"`
	CacheWrite      int64 `json:"cacheWrite"`
	CacheWriteSnake int64 `json:"cache_write"`
	Total           int64 `json:"totalTokens"`
	TotalSnake      int64 `json:"total_tokens"`
}

type rawContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type rawMessage struct {
	Role         string         `json:"role"`
	Content      jsontext.Value `json:"content"`
	Usage        *rawUsage      `json:"usage"`
	StopReason   string         `json:"stopReason"`
	ErrorMessage string         `json:"errorMessage"`
}

type rawEvent struct {
	Type     string      `json:"type"`
	ToolName string      `json:"toolName"`
	Name     string      `json:"name"`
	Tool     string      `json:"tool"`
	Message  *rawMessage `json:"message"`
	Usage    *rawUsage   `json:"usage"`
}

func (r *StreamReducer) processLineLocked(raw []byte) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return
	}

	var ev rawEvent
	if trimmed[0] != '{' {
		r.summary.MalformedLines++
		r.appendPlainLocked(trimmed)
		return
	}
	if err := jsonv2.Unmarshal(trimmed, &ev); err != nil {
		r.summary.MalformedLines++
		r.appendPlainLocked(trimmed)
		return
	}

	switch ev.Type {
	case "tool_execution_start":
		for _, candidate := range []string{ev.ToolName, ev.Name, ev.Tool} {
			if candidate != "" {
				r.summary.LastTool = sanitizeUTF8(candidate)
				break
			}
		}
	case "turn_end":
		if !r.turnCounted {
			r.summary.Turns++
		}
		r.turnCounted = false
	case "message_end":
		if ev.Message != nil && ev.Message.Role == "assistant" {
			r.summary.Turns++
			r.turnCounted = true
			stopReason, _ := truncateUTF8(sanitizeUTF8(strings.TrimSpace(ev.Message.StopReason)), 64)
			r.summary.AssistantStopReason = stopReason
			if errMsg := strings.TrimSpace(ev.Message.ErrorMessage); errMsg != "" {
				truncated, _ := truncateUTF8(sanitizeUTF8(errMsg), r.maxOutputBytes)
				r.summary.AssistantError = truncated
			} else {
				r.summary.AssistantError = ""
			}
			if text, ok := extractAssistantText(ev.Message.Content); ok {
				reply, trunc := truncateUTF8(sanitizeUTF8(text), r.maxOutputBytes)
				r.summary.FinalReply = reply
				r.summary.ReplyTruncated = trunc
				r.sawAssistant = true
			}
		}
	}

	var u *rawUsage
	if ev.Usage != nil {
		u = ev.Usage
	} else if ev.Message != nil && ev.Message.Usage != nil {
		u = ev.Message.Usage
	}
	if u != nil {
		addUsage(&r.summary.Usage, u)
	}
}

func addUsage(dst *Usage, src *rawUsage) {
	if src.Input > 0 {
		dst.Input += src.Input
	}
	if src.Output > 0 {
		dst.Output += src.Output
	}
	cacheRead := src.CacheRead
	if cacheRead == 0 {
		cacheRead = src.CacheReadSnake
	}
	if cacheRead > 0 {
		dst.CacheRead += cacheRead
	}
	cacheWrite := src.CacheWrite
	if cacheWrite == 0 {
		cacheWrite = src.CacheWriteSnake
	}
	if cacheWrite > 0 {
		dst.CacheWrite += cacheWrite
	}
	total := src.Total
	if total == 0 {
		total = src.TotalSnake
	}
	if total > 0 {
		dst.TotalTokens += total
	}
}

func extractAssistantText(raw []byte) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		var s string
		if err := jsonv2.Unmarshal(trimmed, &s); err != nil {
			return "", false
		}
		return s, true
	}
	if trimmed[0] != '[' {
		return "", false
	}
	var blocks []rawContentBlock
	if err := jsonv2.Unmarshal(trimmed, &blocks); err != nil {
		return "", false
	}
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "\n"), true
}

func (r *StreamReducer) appendPlainLocked(line []byte) {
	if r.sawAssistant || r.plainTrunc {
		return
	}
	rem := r.maxOutputBytes - len(r.plainBuf)
	if rem <= 0 {
		r.plainTrunc = true
		return
	}
	if len(r.plainBuf) > 0 {
		r.plainBuf = append(r.plainBuf, '\n')
		rem--
	}
	if len(line) > rem {
		clipped, _ := truncateUTF8(string(line[:min(len(line), rem+utf8.UTFMax)]), rem)
		r.plainBuf = append(r.plainBuf, clipped...)
		r.plainTrunc = true
		return
	}
	r.plainBuf = append(r.plainBuf, line...)
}

func sanitizeUTF8(s string) string {
	return strings.ToValidUTF8(s, "\uFFFD")
}

func truncateUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", len(s) > 0
	}
	if len(s) <= maxBytes {
		return s, false
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	if end > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:end])
		if r == utf8.RuneError && size == 1 {
			// If cutting split a valid multi-byte rune right before end, step back;
			// leave genuine invalid bytes untouched so length stays bounded.
			if next, ok := utf8.DecodeRuneInString(s[end-1:]); next != utf8.RuneError && ok > 1 {
				end--
			}
		}
	}
	return s[:end], true
}
