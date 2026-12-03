// Package proxy forwards requests unchanged to a fixed, trusted upstream.
// Prices are nanodollars per token. Operators configure a single model tariff.
package proxy

import (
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
	"sync"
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
	Tools       []struct{ Type string }
	WebSearch   json.RawMessage `json:"web_search_options"`
	ServiceTier string          `json:"service_tier"`
	Modalities  []string

	Model         string
	Max           int64 `json:"max_tokens"`
	Completion    int64 `json:"max_completion_tokens"`
	N             int
	Stream        bool
	StreamOptions struct {
		Usage bool `json:"include_usage"`
	} `json:"stream_options"`
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		token = ""
	}
	if r.Header.Get("x-api-key") != "" {
		token = r.Header.Get("x-api-key")
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(h.Token)) != 1 || token == "" {
		reject(w, 401, "invalid task credential")
		return
	}
	if r.Method != "POST" || (r.URL.Path != "/v1/messages" && r.URL.Path != "/v1/chat/completions") || (r.URL.RawQuery != "" && !(r.URL.Path == "/v1/messages" && r.URL.RawQuery == "beta=true")) {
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
	if !in.tokenPriced() {
		reject(w, 400, "unpriced provider service or tool")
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
	pause := sync.OnceFunc(h.Pause)
	if e = h.Store.Reserve(h.Task, held); e != nil {
		if errors.Is(e, state.ErrBudget) {
			pause()
			reject(w, 429, e.Error())
		} else if errors.Is(e, state.ErrTaskInactive) {
			reject(w, 409, e.Error())
		} else {
			reject(w, 503, "accounting unavailable")
		}
		return
	}
	// On ambiguous upstream disconnect, the reserved charge remains conservative.
	actual := held
	basis := "no_complete_receipt"
	var reported int64
	var booked int64
	defer func() {
		if held != booked || actual != booked || basis != "" {
			if e := h.Store.FinishCharge(h.Task, held-booked, actual-booked, basis, reported); e != nil {
				panic(e)
			}
		}
		t, e := h.Store.Get(h.Task)
		if e != nil {
			panic(e)
		}
		if t.Spent >= t.Budget {
			pause()
		}
	}()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	upstream, e := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(c.Origin, "/")+r.URL.RequestURI(), bytes.NewReader(raw))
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
			basis = ""
			actual = 0
		}
		if res.StatusCode == 429 {
			pause()
		}
		reject(w, res.StatusCode, "model upstream rejected the request")
		return
	}
	ct := res.Header.Get("Content-Type")
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	m := meter{messages: r.URL.Path == "/v1/messages"}
	if in.Stream {
		if !strings.HasPrefix(ct, "text/event-stream") {
			reject(w, 502, "model did not return SSE")
			return
		}
		flush := http.NewResponseController(w)
		buf := make([]byte, 16<<10)
		var decoder sseEvents
		sent := false
		observe := func(data []byte) error {
			if err := m.observe(data, p, true); err != nil {
				return err
			}
			if m.cost > held {
				// The configured ceiling and the provider's accounting disagree.
				// Preserve the report separately from the funded ledger.
				reported = m.cost
				basis = "receipt_above_reservation"
				pause()
				return state.ErrBudget
			}
			if delta := m.cost - booked; delta > 0 {
				if err := h.Store.Settle(h.Task, delta, delta); err != nil {
					panic(err)
				}
				booked = m.cost
				if booked == held {
					balance, err := h.Store.Get(h.Task)
					if err != nil {
						panic(err)
					}
					if balance.Spent >= balance.Budget {
						pause()
						if m.final {
							basis = ""
						}
						return state.ErrBudget
					}
				}
			}
			if m.final && m.terminal {
				basis = ""
				actual = m.cost
			}
			return nil
		}
		for {
			n, readErr := res.Body.Read(buf)
			if n > 0 {
				if err := decoder.feed(buf[:n], observe); err != nil {
					if !sent {
						if errors.Is(err, state.ErrBudget) {
							reject(w, 429, err.Error())
						} else {
							reject(w, 502, "invalid model stream")
						}
					} else {
						reason := "SBOX_INVALID_MODEL_STREAM"
						if errors.Is(err, state.ErrBudget) {
							reason = state.ErrBudget.Error()
						}
						fmt.Fprintf(w, "\n\nevent: error\ndata: {\"error\":\"%s\"}\n\n", reason)
						flush.Flush()
					}
					return
				}
				if _, err := w.Write(buf[:n]); err != nil {
					return
				}
				sent = true
				if err := flush.Flush(); err != nil {
					return
				}
			}
			if readErr != nil {
				return
			}
		}
	} else {
		b, e := io.ReadAll(io.LimitReader(res.Body, (8<<20)+1))
		if e != nil || len(b) > 8<<20 || m.observe(b, p, false) != nil || !m.final {
			reject(w, 502, "invalid model response")
			return
		}
		if m.cost > held {
			reported = m.cost
			basis = "receipt_above_reservation"
			pause()
			reject(w, 429, state.ErrBudget.Error())
			return
		}
		basis = ""
		actual = m.cost
		if _, e = w.Write(b); e != nil {
			return
		}
	}
}

// Provider-run tools and non-token tariffs require separate pricing. User-defined
// functions execute inside the task and do not introduce a provider-side fee.
func (r request) tokenPriced() bool {
	if len(r.WebSearch) > 0 {
		return false
	}
	switch r.ServiceTier {
	case "", "auto", "default", "standard_only":
	default:
		return false
	}
	for _, tool := range r.Tools {
		switch tool.Type {
		case "", "custom", "function":
		default:
			return false
		}
	}
	for _, mode := range r.Modalities {
		if mode != "text" {
			return false
		}
	}
	return true
}
