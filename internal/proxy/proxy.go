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
	"log"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sbox/internal/state"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Tariff struct {
	Model                                       string
	MaxInput, Input, Cached, CacheWrite, Output int64
}
type Config struct {
	Origin, Key string
	Tariff      Tariff
	Models      map[string]Tariff
}

func (p Tariff) Unpriced() bool {
	return p.Input == -1 && p.Output == -1 && p.Cached == -1 && p.CacheWrite == -1
}

func (c Config) SupportsUSDBudget() bool {
	if c.Tariff.Unpriced() {
		return false
	}
	for _, tariff := range c.Models {
		if tariff.Unpriced() {
			return false
		}
	}
	return true
}
func (c Config) Check() error {
	u, e := url.Parse(c.Origin)
	p := c.Tariff
	if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" || c.Key == "" || p.Model == "" {
		return errors.New("configure a fixed HTTPS model origin, model, tariff and key on the host")
	}
	if p.MaxInput < 1 || p.MaxInput > 10000000 {
		return errors.New("invalid model input ceiling")
	}
	if p.Unpriced() {
		return nil
	}
	for _, v := range []int64{p.Input, p.Cached, p.Output, p.CacheWrite} {
		if v < 0 || v > 10000000 {
			return errors.New("invalid proxy tariff or model input ceiling")
		}
	}
	return nil
}

type Handler struct {
	Registry    *Registry
	Store       *state.Store
	Task, Token string
	Config      Config
	Pause       func()
	TurnContext func() context.Context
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
	Messages []struct {
		Role      string
		Content   json.RawMessage
		ToolCalls []struct{ Type string } `json:"tool_calls"`
	}
	Tools         []struct{ Type string }
	WebSearch     json.RawMessage `json:"web_search_options"`
	ServiceTier   string          `json:"service_tier"`
	ResponseInput json.RawMessage `json:"input"`
	ResponseMax   int64           `json:"max_output_tokens"`
	Modalities    []string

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
	if r.Method != "POST" || (r.URL.Path != "/v1/messages" && r.URL.Path != "/v1/chat/completions" && r.URL.Path != "/v1/responses") || (r.URL.RawQuery != "" && !(r.URL.Path == "/v1/messages" && r.URL.RawQuery == "beta=true")) {
		reject(w, 404, "unsupported model endpoint")
		return
	}
	c := h.Config
	raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 48<<20))
	var in request
	if e != nil || json.Unmarshal(raw, &in) != nil || in.N > 1 || in.N < 0 {
		reject(w, 400, "invalid request or unpriced model")
		return
	}
	outputLimit := int64(1000000)
	vision := true
	if h.Registry != nil {
		route, ok := h.Registry.Table().Lookup(in.Model)
		if !ok || !route.Profile.Enabled {
			reject(w, 400, "model is not enabled")
			return
		}
		paths := map[string]string{"anthropic-messages": "/v1/messages", "openai-completions": "/v1/chat/completions", "openai-responses": "/v1/responses"}
		if r.URL.Path != paths[route.Profile.API] {
			reject(w, 400, "request API does not match model profile")
			return
		}
		if route.key == "" {
			reject(w, 503, "model credential missing")
			return
		}
		c.Origin, c.Key, c.Tariff = route.Profile.BaseURL, route.key, route.tariff()
		outputLimit = route.Profile.MaxOutput
		vision = route.Profile.Vision
		if route.Profile.Upstream != in.Model {
			var envelope map[string]json.RawMessage
			if e = json.Unmarshal(raw, &envelope); e != nil {
				reject(w, 400, "invalid model request")
				return
			}
			envelope["model"], _ = json.Marshal(route.Profile.Upstream)
			raw, e = json.Marshal(envelope)
			if e != nil {
				reject(w, 400, "invalid model request")
				return
			}
		}
	} else if err := c.Check(); err != nil {
		reject(w, 503, err.Error())
		return
	} else if in.Model != c.Tariff.Model {
		price, ok := c.Models[in.Model]
		if !ok || price.Model != in.Model {
			reject(w, 400, "model is not enabled")
			return
		}
		c.Tariff = price
		if err := c.Check(); err != nil {
			reject(w, 503, err.Error())
			return
		}
	}
	if !in.tokenPriced() {
		reject(w, 400, "unpriced provider service or tool")
		return
	}
	maxOutput := max(in.Max, in.Completion, in.ResponseMax)
	if maxOutput <= 0 || maxOutput > outputLimit {
		reject(w, 400, "a bounded output token limit is required")
		return
	}
	if r.URL.Path == "/v1/chat/completions" && in.Stream && !in.StreamOptions.Usage {
		reject(w, 400, "stream_options.include_usage is required")
		return
	}
	p := c.Tariff
	task, err := h.Store.Get(h.Task)
	if err != nil {
		reject(w, 503, "accounting unavailable")
		return
	}
	unlimited := task.UnlimitedBudget()
	if p.Unpriced() {
		if !task.IsMaster() && task.Budget > 0 {
			reject(w, 409, "USD budget requires a priced model")
			return
		}
		p.Input, p.Output, p.CacheWrite, p.Cached = 0, 0, 0, 0
	}
	input, err := in.inputReservation(int64(len(raw)), p.MaxInput, vision)
	if err != nil {
		reject(w, 400, err.Error())
		return
	}
	held := state.Usage{Tokens: input + maxOutput, NUSD: input*max(p.Cached, p.CacheWrite, p.Input) + maxOutput*p.Output}
	pause := sync.OnceFunc(func() {
		if h.Pause != nil {
			h.Pause()
		}
	})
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
	var reported, booked, released state.Usage
	// Leave an unresolved reservation intact for startup reconciliation. A
	// failed ledger write cannot authorize sending a successful receipt.
	accountingUnavailable := errors.New("accounting unavailable")
	ledgerFailed := false
	ledgerFault := func(err error) error {
		ledgerFailed = true
		log.Printf("task %s: could not reconcile model usage: %v", h.Task, err)
		pause()
		return accountingUnavailable
	}
	settle := sync.OnceValue(func() error {
		if ledgerFailed {
			return accountingUnavailable
		}
		if held != released || actual != booked || basis != "" {
			remHeld := held.Sub(released)
			remActual := actual.Sub(booked)
			if remActual.Tokens < 0 {
				remActual.Tokens = 0
			}
			if remActual.NUSD < 0 {
				remActual.NUSD = 0
			}
			if err := h.Store.FinishCharge(h.Task, remHeld, remActual, basis, reported); err != nil {
				return ledgerFault(err)
			}
		}
		t, err := h.Store.Get(h.Task)
		if err != nil {
			return ledgerFault(err)
		}
		if t.Exhausted() {
			pause()
		}
		return nil
	})
	defer settle()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if h.TurnContext != nil {
		if turnCtx := h.TurnContext(); turnCtx != nil {
			stopTurn := context.AfterFunc(turnCtx, cancel)
			defer stopTurn()
		}
	}
	upstream, e := http.NewRequestWithContext(ctx, "POST", endpoint(c.Origin, r.URL.RequestURI()), bytes.NewReader(raw))
	if e != nil {
		panic(e)
	}
	upstream.Header.Set("Content-Type", "application/json")
	if r.URL.Path == "/v1/messages" {
		upstream.Header.Set("x-api-key", c.Key)
		version := r.Header.Get("anthropic-version")
		if version == "" {
			version = "2023-06-01"
		}
		upstream.Header.Set("anthropic-version", version)
		for _, beta := range r.Header.Values("anthropic-beta") {
			upstream.Header.Add("anthropic-beta", beta)
		}
	} else {
		upstream.Header.Set("Authorization", "Bearer "+c.Key)
	}
	// A Go transport cannot send the model request before GotConn. Release
	// a failed DNS/dial/TLS reservation; keep conservative accounting if the
	// request might have reached the provider or a custom transport was used.
	var acquired atomic.Bool
	_, standard := h.Client.Transport.(*http.Transport)
	standard = standard || h.Client.Transport == nil
	if standard {
		upstream = upstream.WithContext(httptrace.WithClientTrace(upstream.Context(), &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { acquired.Store(true) },
		}))
	}
	res, e := h.Client.Do(upstream)
	if e != nil {
		if standard && !acquired.Load() {
			actual, basis = state.Usage{}, ""
		}
		reject(w, 502, "model upstream connection failed")
		return
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		if res.StatusCode >= 400 && res.StatusCode < 500 {
			basis = ""
			actual = state.Usage{}
		}
		if res.StatusCode == http.StatusTooManyRequests {
			// A provider's retry window does not exhaust this task's budget.
			if value := res.Header.Get("Retry-After"); value != "" {
				if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
					w.Header().Set("Retry-After", strconv.FormatUint(seconds, 10))
				} else if when, err := http.ParseTime(value); err == nil {
					w.Header().Set("Retry-After", when.UTC().Format(http.TimeFormat))
				}
			}
			reject(w, res.StatusCode, "MODEL_RATE_LIMITED")
			return
		}
		reject(w, res.StatusCode, "model upstream rejected the request")
		return
	}
	ct := res.Header.Get("Content-Type")
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	m := meter{messages: r.URL.Path == "/v1/messages", responses: r.URL.Path == "/v1/responses"}
	receipt := func() (state.Usage, bool) {
		usage := state.Usage{Tokens: m.tokens, NUSD: m.cost}
		if !unlimited && (usage.Tokens > held.Tokens || usage.NUSD > held.NUSD) {
			reported, basis = usage, "receipt_above_reservation"
			pause()
			return usage, false
		}
		return usage, true
	}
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
			usage, funded := receipt()
			if !funded {
				return state.ErrBudget
			}
			if delta := usage.Sub(booked); delta != (state.Usage{}) {
				rem := held.Sub(released)
				release := state.Usage{
					Tokens: min(max(delta.Tokens, 0), rem.Tokens),
					NUSD:   min(max(delta.NUSD, 0), rem.NUSD),
				}
				if err := h.Store.FinishCharge(h.Task, release, delta, "", state.Usage{}); err != nil {
					return ledgerFault(err)
				}
				booked = usage
				released.Tokens += release.Tokens
				released.NUSD += release.NUSD
				if !unlimited && (booked.Tokens == held.Tokens || (held.NUSD > 0 && booked.NUSD == held.NUSD)) {
					balance, err := h.Store.Get(h.Task)
					if err != nil {
						return ledgerFault(err)
					}
					if balance.Exhausted() {
						pause()
						if m.final {
							basis = ""
							actual = usage
						}
						return state.ErrBudget
					}
				}
			}
			if m.final && m.terminal {
				basis = ""
				actual = usage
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
						} else if errors.Is(err, accountingUnavailable) {
							reject(w, 503, accountingUnavailable.Error())
						} else {
							reject(w, 502, "invalid model stream")
						}
					} else {
						reason := "SBOX_INVALID_MODEL_STREAM"
						if errors.Is(err, state.ErrBudget) {
							reason = state.ErrBudget.Error()
						} else if errors.Is(err, accountingUnavailable) {
							reason = "SBOX_ACCOUNTING_UNAVAILABLE"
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
		usage, funded := receipt()
		if !funded {
			reject(w, 429, state.ErrBudget.Error())
			return
		}
		basis = ""
		actual = usage
		if err := settle(); err != nil {
			reject(w, 503, accountingUnavailable.Error())
			return
		}
		if _, e = w.Write(b); e != nil {
			return
		}
	}
}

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
