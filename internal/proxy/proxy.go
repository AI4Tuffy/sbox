// Package proxy forwards requests unchanged to a fixed, trusted upstream.
// Prices are nanodollars per token. Operators configure a single model tariff.
package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sbox/internal/state"
	"strings"
	"time"
)

type Tariff struct {
	Model                                       string
	MaxInput, Input, Cached, CacheWrite, Output int64
}
type Config struct {
	Origin, Key string
	Tariff      Tariff
}

func (c Config) Check() error {
	u, e := url.Parse(c.Origin)
	p := c.Tariff
	if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" || c.Key == "" || p.Model == "" {
		return errors.New("configure a fixed HTTPS model origin, model, tariff and key on the host")
	}
	for _, v := range []int64{p.MaxInput, p.Input, p.Cached, p.Output, p.CacheWrite} {
		if v < 1 || v > 10000000 {
			return errors.New("invalid proxy tariff or model input ceiling")
		}
	}
	return nil
}

type Handler struct {
	Store       *state.Store
	Task, Token string
	Config      Config
	Pause       func()
	Client      *http.Client
}

func Client() *http.Client {
	return &http.Client{Timeout: 30 * time.Minute, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
}
func reject(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

type request struct {
	Model         string
	Max           int64 `json:"max_tokens"`
	Completion    int64 `json:"max_completion_tokens"`
	N             int
	Stream        bool
	StreamOptions struct {
		Usage bool `json:"include_usage"`
	} `json:"stream_options"`
}
type usage struct {
	Input      int64 `json:"input_tokens"`
	Read       int64 `json:"cache_read_input_tokens"`
	Write      int64 `json:"cache_creation_input_tokens"`
	Output     int64 `json:"output_tokens"`
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	Details    struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u usage) cost(p Tariff) int64 {
	return (u.Input+u.Prompt-u.Details.Cached)*p.Input + (u.Read+u.Details.Cached)*p.Cached + u.Write*p.CacheWrite + (u.Output+u.Completion)*p.Output
}

type meter struct {
	u        usage
	terminal bool
	seen     bool
}

func (m *meter) parse(b []byte) error {
	if bytes.Equal(b, []byte("[DONE]")) {
		m.terminal = true
		return nil
	}
	var ev struct {
		Type    string
		Usage   *usage
		Message struct{ Usage *usage }
	}
	if e := json.Unmarshal(b, &ev); e != nil {
		return e
	}
	if ev.Type == "message_stop" {
		m.terminal = true
	}
	if ev.Message.Usage != nil {
		m.u = *ev.Message.Usage
		m.seen = true
	}
	if ev.Usage != nil {
		if ev.Type == "message_delta" {
			m.u.Output = ev.Usage.Output
		} else {
			m.u = *ev.Usage
		}
		m.seen = true
	}
	return nil
}
func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.Header.Get("x-api-key") != "" {
		token = r.Header.Get("x-api-key")
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(h.Token)) != 1 || token == "" {
		reject(w, 401, "invalid task credential")
		return
	}
	if r.Method != "POST" || (r.URL.Path != "/v1/messages" && r.URL.Path != "/v1/chat/completions") || r.URL.RawQuery != "" {
		reject(w, 404, "unsupported model endpoint")
		return
	}
	c := h.Config
	if e := c.Check(); e != nil {
		reject(w, 503, e.Error())
		return
	}
	raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	var in request
	if e != nil || json.Unmarshal(raw, &in) != nil || in.Model != c.Tariff.Model || in.N > 1 || in.N < 0 {
		reject(w, 400, "invalid request or unpriced model")
		return
	}
	maxOutput := max(in.Max, in.Completion)
	if maxOutput <= 0 || maxOutput > 1000000 {
		reject(w, 400, "a bounded output token limit is required")
		return
	}
	if r.URL.Path == "/v1/chat/completions" && in.Stream && !in.StreamOptions.Usage {
		reject(w, 400, "stream_options.include_usage is required")
		return
	}
	p := c.Tariff
	held := p.MaxInput*max(p.Cached, p.CacheWrite, p.Input) + maxOutput*p.Output
	if e = h.Store.Reserve(h.Task, held); e != nil {
		if errors.Is(e, state.ErrBudget) {
			h.Pause()
			reject(w, 429, e.Error())
		} else {
			reject(w, 503, "accounting unavailable")
		}
		return
	}
	// On ambiguous upstream disconnect, the reserved charge remains conservative.
	actual := held
	defer func() {
		if e := h.Store.Settle(h.Task, held, actual); e != nil {
			panic(e)
		}
		t, e := h.Store.Get(h.Task)
		if e != nil {
			panic(e)
		}
		if t.Spent >= t.Budget {
			h.Pause()
		}
	}()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	upstream, e := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(c.Origin, "/")+r.URL.Path, bytes.NewReader(raw))
	if e != nil {
		panic(e)
	}
	upstream.Header.Set("Content-Type", "application/json")
	if r.URL.Path == "/v1/messages" {
		upstream.Header.Set("x-api-key", c.Key)
		upstream.Header.Set("anthropic-version", "2023-06-01")
	} else {
		upstream.Header.Set("Authorization", "Bearer "+c.Key)
	}
	res, e := h.Client.Do(upstream)
	if e != nil {
		reject(w, 502, "model upstream connection failed")
		return
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		if res.StatusCode >= 400 && res.StatusCode < 500 {
			actual = 0
		}
		if res.StatusCode == 429 {
			h.Pause()
		}
		reject(w, res.StatusCode, "model upstream rejected the request")
		return
	}
	ct := res.Header.Get("Content-Type")
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	m := meter{}
	if in.Stream {
		if !strings.HasPrefix(ct, "text/event-stream") {
			reject(w, 502, "model did not return SSE")
			return
		}
		flush := http.NewResponseController(w)
		reader := bufio.NewReaderSize(res.Body, 64<<10)
		var line []byte
		for {
			piece, part, err := reader.ReadLine()
			if err != nil {
				if err != io.EOF {
					return
				}
				break
			}
			if len(line)+len(piece) > 2<<20 {
				return
			}
			line = append(line, piece...)
			if part {
				continue
			}
			if bytes.HasPrefix(line, []byte("data:")) {
				if m.parse(bytes.TrimSpace(line[5:])) != nil {
					return
				}
				if m.u.cost(p) > held {
					fmt.Fprint(w, "event: error\ndata: {\"error\":\"SBOX_BUDGET_EXCEEDED\"}\n\n")
					flush.Flush()
					h.Pause()
					return
				}
			}
			if _, e = w.Write(append(line, '\n')); e != nil {
				return
			}
			if e = flush.Flush(); e != nil {
				return
			}
			line = line[:0]
		}
	} else {
		b, e := io.ReadAll(io.LimitReader(res.Body, (8<<20)+1))
		if e != nil || len(b) > 8<<20 || m.parse(b) != nil {
			reject(w, 502, "invalid model response")
			return
		}
		m.terminal = true
		if _, e = w.Write(b); e != nil {
			return
		}
	}
	if m.seen && m.terminal {
		cost := m.u.cost(p)
		if cost >= 0 {
			actual = cost
		}
	}
}
