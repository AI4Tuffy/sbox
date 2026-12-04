package control

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"sbox/internal/proxy"
	"sbox/internal/state"
)

func (c *Core) modelRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if c.Registry == nil {
			jsonOut(w, 200, []proxy.ModelView{})
			return
		}
		jsonOut(w, 200, c.Registry.Table().List())
	})
	for _, path := range []string{"POST /api/v1/models", "PATCH /api/v1/models/{profile}", "DELETE /api/v1/models/{profile}", "POST /api/v1/models/{profile}/test"} {
		mux.HandleFunc(path, c.changeModel)
	}
}
func (c *Core) changeModel(w http.ResponseWriter, r *http.Request) {
	if c.Registry == nil {
		jsonOut(w, 503, map[string]string{"error": "model registry unavailable"})
		return
	}
	id := r.PathValue("profile")
	route, exists := c.Registry.Table().Lookup(id)
	if id != "" && !exists {
		fail(w, sql.ErrNoRows)
		return
	}
	if r.Method == "DELETE" {
		if err := c.Registry.Delete(id); err != nil {
			fail(w, conflict(err.Error()))
			return
		}
		w.WriteHeader(204)
		return
	}
	if strings.HasSuffix(r.Pattern, "/test") {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		start := time.Now()
		if err := route.Probe(ctx); err != nil {
			jsonOut(w, 502, map[string]any{"ok": false, "latency_ms": time.Since(start).Milliseconds(), "error": err.Error()})
			return
		}
		jsonOut(w, 200, map[string]any{"ok": true, "latency_ms": time.Since(start).Milliseconds()})
		return
	}
	p := state.ModelProfile{Enabled: true, DefaultThinking: "off", Input: -1, Output: -1, Cached: -1, CacheWrite: -1}
	if exists {
		p = route.Profile
	}
	var payload map[string]json.RawMessage
	if err := body(w, r, &payload); err != nil {
		fail(w, err)
		return
	}
	revision := route.Profile.Updated
	if raw, ok := payload["updated_at"]; ok {
		if err := json.Unmarshal(raw, &revision); err != nil {
			fail(w, invalid("invalid model revision"))
			return
		}
		delete(payload, "updated_at")
	}
	key := ""
	if raw, ok := payload["api_key"]; ok {
		if err := json.Unmarshal(raw, &key); err != nil {
			fail(w, invalid("invalid API key"))
			return
		}
		delete(payload, "api_key")
	}
	delete(payload, "has_key")
	delete(payload, "key_hint")
	raw, err := json.Marshal(payload)
	if err != nil {
		fail(w, err)
		return
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&p); err != nil {
		fail(w, invalid("invalid model profile fields"))
		return
	}
	if exists && p.ID != id {
		fail(w, invalid("model ID is immutable"))
		return
	}
	err = c.Registry.Save(p, key, revision)
	if errors.Is(err, proxy.ErrModelConflict) {
		fail(w, conflict("model changed; reload the profile"))
		return
	}
	if err != nil {
		fail(w, invalid(err.Error()))
		return
	}
	for _, view := range c.Registry.Table().List() {
		if view.ID == p.ID {
			code := 200
			if !exists {
				code = 201
			}
			jsonOut(w, code, view)
			return
		}
	}
}

func (c *Core) setTaskModel(t *state.Task, id, level string) error {
	if c.Registry == nil {
		return nil
	}
	table := c.Registry.Table()
	if id == "" {
		id = table.Default(t.ID == "master")
	}
	if id == "" && level == "" {
		t.ModelID = ""
		t.ThinkingLevel = ""
		return nil
	}
	route, ok := table.Lookup(id)
	if !ok || !route.Profile.Enabled {
		return invalid("select an enabled model")
	}
	if level == "" {
		level = route.Profile.DefaultThinking
	}
	if !proxy.ValidThinking(level) || (!route.Profile.Thinking && level != "off") {
		return invalid("model does not support the selected thinking level")
	}
	if t.Engine == "claude" && route.Profile.API != "anthropic-messages" {
		return invalid("Claude requires an Anthropic Messages model")
	}
	if t.Budget > 0 && route.Profile.Input < 0 {
		return invalid("USD budget requires a priced model")
	}
	t.ModelID = id
	t.ThinkingLevel = level
	return nil
}

func (c *Core) writePiModels(dir string) error {
	models := []map[string]any{}
	for _, p := range c.Registry.Table().List() {
		if !p.Enabled {
			continue
		}
		input := []string{"text"}
		if p.Vision {
			input = append(input, "image")
		}
		base := "http://127.0.0.1:8174"
		if p.API != "anthropic-messages" {
			base += "/v1"
		}
		models = append(models, map[string]any{"id": p.ID, "name": p.Name, "api": p.API, "baseUrl": base, "contextWindow": p.ContextWindow, "maxTokens": p.MaxOutput, "input": input, "reasoning": p.Thinking})
	}
	config := map[string]any{"providers": map[string]any{"sbox": map[string]any{"baseUrl": "http://127.0.0.1:8174", "apiKey": "SBOX_TASK_TOKEN", "models": models}}}
	data, err := json.Marshal(config)
	if err != nil {
		return err
	}
	return writeAgentInput(filepath.Join(dir, "models.json"), data)
}
func (c *Core) priced(model string) bool {
	if c.Registry == nil {
		return c.Proxy.SupportsUSDBudget()
	}
	t := c.Registry.Table()
	if model == "" {
		model = t.Default(false)
	}
	r, ok := t.Lookup(model)
	return ok && r.Profile.Input >= 0
}
