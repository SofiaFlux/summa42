package teb

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"sync"
)

const maxMeterJSONBytes = 1 << 20

// usageMeter wraps an upstream response body to capture token usage incrementally
// without buffering full SSE streams.
type usageMeter struct {
	body      io.ReadCloser
	sse       bool
	capture   bool
	mu        sync.Mutex
	lineBuf   bytes.Buffer
	jsonBuf   bytes.Buffer
	inTokens  int64
	outTokens int64
	completed bool
	sawEOF    bool
	failed    bool
}

func newUsageMeter(body io.ReadCloser, contentType string) *usageMeter {
	ct := strings.ToLower(contentType)
	return &usageMeter{
		body:    body,
		sse:     strings.Contains(ct, "text/event-stream"),
		capture: strings.Contains(ct, "application/json"),
	}
}

func (m *usageMeter) Read(p []byte) (int, error) {
	n, err := m.body.Read(p)
	m.mu.Lock()
	defer m.mu.Unlock()
	if n > 0 {
		if m.sse {
			m.consumeSSEBytes(p[:n])
		} else if m.capture && m.jsonBuf.Len() < maxMeterJSONBytes {
			rem := maxMeterJSONBytes - m.jsonBuf.Len()
			if n < rem {
				rem = n
			}
			_, _ = m.jsonBuf.Write(p[:rem])
		}
	}
	if err == io.EOF {
		m.sawEOF = true
		if m.sse {
			m.consumeSSEBytes([]byte("\n"))
		} else if m.capture {
			m.parseJSONUsage()
		}
	} else if err != nil {
		m.failed = true
	}
	return n, err
}

func (m *usageMeter) Close() error {
	return m.body.Close()
}

func (m *usageMeter) result(httpStatus int, transportFailed bool) (int64, int64, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if transportFailed || m.failed || !m.sawEOF || (m.sse && !m.completed) {
		return m.inTokens, m.outTokens, "UNKNOWN"
	}
	if httpStatus >= 400 {
		return m.inTokens, m.outTokens, "UPSTREAM_ERROR"
	}
	return m.inTokens, m.outTokens, "OK"
}

func (m *usageMeter) consumeSSEBytes(chunk []byte) {
	for _, b := range chunk {
		if b == '\r' {
			continue
		}
		if b != '\n' {
			m.lineBuf.WriteByte(b)
			continue
		}
		line := strings.TrimSpace(m.lineBuf.String())
		m.lineBuf.Reset()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		m.parseSSEEvent(data)
	}
}

func (m *usageMeter) parseSSEEvent(data string) {
	var ev struct {
		Type    string `json:"type"`
		Message *struct {
			Usage *usageCounts `json:"usage"`
		} `json:"message"`
		Usage    *usageCounts `json:"usage"`
		Response *struct {
			Usage *usageCounts `json:"usage"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(data), &ev); err != nil {
		m.failed = true
		return
	}
	switch ev.Type {
	case "message_start":
		if ev.Message != nil && ev.Message.Usage != nil {
			m.addCounts(ev.Message.Usage)
		}
	case "message_delta":
		if ev.Usage != nil {
			m.addCounts(ev.Usage)
		}
	case "message_stop":
		m.completed = true
	case "response.completed":
		if ev.Response != nil && ev.Response.Usage != nil {
			m.addCounts(ev.Response.Usage)
		}
		m.completed = true
	}
}

func (m *usageMeter) parseJSONUsage() {
	var payload struct {
		Usage *usageCounts `json:"usage"`
	}
	if err := json.Unmarshal(m.jsonBuf.Bytes(), &payload); err == nil && payload.Usage != nil {
		m.addCounts(payload.Usage)
	}
}

func (m *usageMeter) addCounts(u *usageCounts) {
	if u.InputTokens > 0 {
		m.inTokens = u.InputTokens
	}
	if u.OutputTokens > 0 {
		m.outTokens = u.OutputTokens
	}
}

type usageCounts struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}
