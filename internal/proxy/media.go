package proxy

import (
	"encoding/json"
	"errors"
	"sbox/internal/media"
	"strings"
)

type contentSize struct {
	encoded, tokens int64
	unbounded       bool
}

func (s *contentSize) image(url, mime, data string, vision bool) error {
	if !vision {
		return errors.New("selected model does not support image input")
	}
	if url != "" {
		head, payload, ok := strings.Cut(url, ",")
		if !ok || !strings.HasPrefix(head, "data:image/") || !strings.HasSuffix(head, ";base64") {
			return errors.New("only inline image data URLs are supported")
		}
		mime = strings.TrimSuffix(strings.TrimPrefix(head, "data:"), ";base64")
		data = payload
	}
	tokens, err := media.ImageTokens(mime, data)
	if err != nil {
		return err
	}
	s.encoded += int64(len(data))
	s.tokens += tokens
	return nil
}
func (s *contentSize) content(raw json.RawMessage, tools, vision bool) error {
	if len(raw) > 0 && raw[0] == '"' {
		return nil
	}
	var parts []struct {
		Type    string
		Content json.RawMessage
		Source  struct {
			Type, Data string
			MIME       string `json:"media_type"`
		}
		ImageURL json.RawMessage `json:"image_url"`
	}
	if json.Unmarshal(raw, &parts) != nil || len(parts) == 0 {
		s.unbounded = true
		return nil
	}
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text", "output_text":
		case "tool_use":
			if !tools {
				s.unbounded = true
			}
		case "tool_result":
			if !tools {
				s.unbounded = true
			}
			if err := s.content(p.Content, false, vision); err != nil {
				return err
			}
		case "image":
			if p.Source.Type != "base64" {
				return errors.New("only inline image data is supported")
			}
			if err := s.image("", p.Source.MIME, p.Source.Data, vision); err != nil {
				return err
			}
		case "image_url", "input_image":
			var address string
			if json.Unmarshal(p.ImageURL, &address) != nil {
				var obj struct{ URL string }
				if json.Unmarshal(p.ImageURL, &obj) != nil {
					return media.ErrImage
				}
				address = obj.URL
			}
			if address == "" {
				return media.ErrImage
			}
			if err := s.image(address, "", "", vision); err != nil {
				return err
			}
		case "input_file":
			return errors.New("external model files are unsupported")
		default:
			s.unbounded = true
		}
	}
	return nil
}
func (r request) inputReservation(size, ceiling int64, vision bool) (int64, error) {
	s := contentSize{}
	n := len(r.Messages)
	for _, m := range r.Messages {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 && (len(m.Content) == 0 || string(m.Content) == "null") {
			for _, call := range m.ToolCalls {
				if call.Type != "function" {
					s.unbounded = true
				}
			}
			continue
		}
		if err := s.content(m.Content, true, vision); err != nil {
			return 0, err
		}
	}
	if len(r.ResponseInput) > 0 {
		n++
		if r.ResponseInput[0] != '"' {
			var inputs []struct {
				Type    string
				Content json.RawMessage
			}
			if err := json.Unmarshal(r.ResponseInput, &inputs); err != nil {
				return 0, errors.New("invalid Responses input")
			}
			for _, item := range inputs {
				switch item.Type {
				case "function_call", "function_call_output", "reasoning":
				case "", "message":
					if err := s.content(item.Content, true, vision); err != nil {
						return 0, err
					}
				default:
					return 0, errors.New("unsupported Responses input item")
				}
			}
		}
	}
	if s.unbounded || n == 0 {
		return ceiling, nil
	}
	return min(ceiling, 2*max(0, size-s.encoded)+512+32*int64(n)+s.tokens), nil
}
