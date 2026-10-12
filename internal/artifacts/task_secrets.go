package artifacts

import (
	"encoding/json"
	"strings"
)

// ScreenTaskCause removes root completion credentials before projecting an
// ECS failure outside trusted history readers. It also screens copies in stop
// reasons. Malformed payloads naming these fields are withheld completely.
func ScreenTaskCause(raw string) string {
	const token = "MAR_ECS_COMPLETION_TOKEN"
	var value any
	if json.Unmarshal([]byte(raw), &value) != nil {
		if strings.Contains(strings.ToLower(raw), strings.ToLower(token)) || strings.Contains(strings.ToLower(raw), "capability") {
			return ""
		}
		return raw
	}
	var secrets []string
	var find func(any)
	find = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if strings.EqualFold(k, "name") && val == token {
					for key, secret := range x {
						if strings.EqualFold(key, "value") {
							if text, ok := secret.(string); ok && text != "" {
								secrets = append(secrets, text)
							}
						}
					}
				}
				if strings.EqualFold(k, "capability") {
					if text, ok := val.(string); ok && text != "" {
						secrets = append(secrets, text)
					}
				}
				find(val)
			}
		case []any:
			for _, item := range x {
				find(item)
			}
		}
	}
	find(value)
	var screen func(any) any
	screen = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if strings.EqualFold(k, "capability") {
					delete(x, k)
				} else {
					x[k] = screen(val)
				}
			}
			return x
		case []any:
			out := make([]any, 0, len(x))
			for _, item := range x {
				if env, ok := item.(map[string]any); ok {
					omit := false
					for k, v := range env {
						if strings.EqualFold(k, "name") && v == token {
							omit = true
						}
					}
					if omit {
						continue
					}
				}
				out = append(out, screen(item))
			}
			return out
		case string:
			for _, secret := range secrets {
				x = strings.ReplaceAll(x, secret, "[redacted]")
			}
			return x
		default:
			return x
		}
	}
	body, err := json.Marshal(screen(value))
	if err != nil {
		return ""
	}
	return string(body)
}
