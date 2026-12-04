package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
)

type usage struct {
	InputDetails struct {
		Cached *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	Input      *int64 `json:"input_tokens"`
	Read       *int64 `json:"cache_read_input_tokens"`
	Write      *int64 `json:"cache_creation_input_tokens"`
	Output     *int64 `json:"output_tokens"`
	Prompt     *int64 `json:"prompt_tokens"`
	Completion *int64 `json:"completion_tokens"`
	Details    struct {
		Cached *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

type meter struct {
	responses                    bool
	messages                     bool
	input, output, cached, write int64
	start, final, terminal       bool
	cost, tokens                 int64
}

func count(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

var errReceipt = errors.New("invalid upstream usage receipt")

func (m *meter) observe(data []byte, p Tariff, streaming bool) error {
	if bytes.Equal(data, []byte("[DONE]")) && !m.messages {
		m.terminal = true
		return nil
	}
	var event struct {
		Type     string
		Usage    *usage
		Message  struct{ Usage *usage }
		Response struct{ Usage *usage }
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return err
	}
	u := event.Usage
	if m.responses {
		if streaming {
			if event.Type != "response.completed" && event.Type != "response.incomplete" {
				return nil
			}
			u = event.Response.Usage
		}
		if u == nil {
			return errReceipt
		}
		u.Prompt, u.Completion, u.Details.Cached = u.Input, u.Output, u.InputDetails.Cached
	}
	if m.messages && streaming {
		switch event.Type {
		case "message_stop":
			m.terminal = true
			return nil
		case "message_start":
			u = event.Message.Usage
		case "message_delta":
		default:
			return nil
		}
	}
	if u == nil {
		return nil
	}
	if m.terminal {
		return errReceipt
	}
	if m.messages {
		if !streaming || event.Type == "message_start" {
			if u.Input == nil {
				return errReceipt
			}
			m.start = true
		}
		if u.Input != nil {
			m.input = *u.Input
		}
		if u.Read != nil {
			m.cached = *u.Read
		}
		if u.Write != nil {
			m.write = *u.Write
		}
		if u.Output != nil {
			m.output = *u.Output
		}
		m.final = m.start && u.Output != nil && (!streaming || event.Type == "message_delta")
	} else {
		if u.Prompt == nil || u.Completion == nil {
			return errReceipt
		}
		m.cached = count(u.Details.Cached)
		if *u.Prompt < 0 || m.cached < 0 || m.cached > *u.Prompt {
			return errReceipt
		}
		m.input = *u.Prompt - m.cached
		m.output = *u.Completion
		m.start, m.final = true, true
	}
	var cost, tokens int64
	for _, line := range [4][2]int64{{m.input, p.Input}, {m.output, p.Output}, {m.cached, p.Cached}, {m.write, p.CacheWrite}} {
		q, price := line[0], line[1]
		if q < 0 || q > math.MaxInt64-tokens || (price > 0 && q > (math.MaxInt64-cost)/price) {
			return errReceipt
		}
		tokens += q
		cost += q * price
	}
	if cost < m.cost || tokens < m.tokens {
		return errReceipt
	}
	if m.responses && m.final {
		m.terminal = true
	}
	m.cost, m.tokens = cost, tokens
	return nil
}

// The metering tap receives original transport chunks and assembles only
// data fields for one SSE event. Downstream writes keep the original bytes.
type sseEvents struct {
	line, data []byte
	skipLF     bool
	first      bool
}

const maxEventBytes = 2 << 20

func (s *sseEvents) feed(chunk []byte, event func([]byte) error) error {
	for len(chunk) > 0 {
		if s.skipLF {
			s.skipLF = false
			if chunk[0] == '\n' {
				chunk = chunk[1:]
				continue
			}
		}
		i := bytes.IndexAny(chunk, "\r\n")
		size := i
		if i < 0 {
			size = len(chunk)
		}
		if len(s.line)+size > maxEventBytes {
			return errors.New("upstream SSE line too large")
		}
		if i < 0 {
			s.line = append(s.line, chunk...)
			return nil
		}
		line := chunk[:i]
		if len(s.line) > 0 {
			s.line = append(s.line, line...)
			line = s.line
		}
		s.skipLF = chunk[i] == '\r'
		chunk = chunk[i+1:]
		if !s.first {
			s.first = true
			line = bytes.TrimPrefix(line, []byte{0xef, 0xbb, 0xbf})
		}
		switch {
		case len(line) == 0 && len(s.data) > 0:
			if e := event(s.data[:len(s.data)-1]); e != nil {
				return e
			}
			s.data = s.data[:0]
		case bytes.HasPrefix(line, []byte("data:")) || bytes.Equal(line, []byte("data")):
			field := bytes.TrimPrefix(bytes.TrimPrefix(line, []byte("data")), []byte(":"))
			field = bytes.TrimPrefix(field, []byte(" "))
			if len(s.data)+len(field)+1 > maxEventBytes {
				return errors.New("upstream SSE event too large")
			}
			s.data = append(s.data, field...)
			s.data = append(s.data, '\n')
		}
		s.line = s.line[:0]
	}
	return nil
}
