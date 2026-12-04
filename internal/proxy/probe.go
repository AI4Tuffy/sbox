package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

func (p Route) Probe(ctx context.Context) error {
	if p.key == "" {
		return errors.New("model credential is missing")
	}
	path := "/v1/chat/completions"
	payload := map[string]any{"model": p.Profile.Upstream, "messages": []any{map[string]string{"role": "user", "content": "Reply OK."}}, "max_tokens": 1}
	switch p.Profile.API {
	case "anthropic-messages":
		path = "/v1/messages"
	case "openai-responses":
		path = "/v1/responses"
		payload = map[string]any{"model": p.Profile.Upstream, "input": "Reply OK.", "max_output_tokens": min(int64(16), p.Profile.MaxOutput)}
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint(p.Profile.BaseURL, path), bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.Profile.API == "anthropic-messages" {
		req.Header.Set("x-api-key", p.key)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
	res, err := Client().Do(req)
	if err != nil {
		return fmt.Errorf("model connection: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("upstream returned HTTP %d", res.StatusCode)
	}
	var receipt struct {
		Model string
		Error json.RawMessage
	}
	if err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&receipt); err != nil || receipt.Model == "" || len(receipt.Error) > 0 && string(receipt.Error) != "null" {
		return errors.New("upstream did not return a model response")
	}
	return nil
}
