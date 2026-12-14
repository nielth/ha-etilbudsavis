// Package ha integrates with Home Assistant: MQTT discovery entities for
// prices, deals and stock, a to-do list mirror of the shopping list, and
// events/notifications for deals and expiring food.
package ha

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// REST is a minimal Home Assistant REST API client.
type REST struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

func NewREST(baseURL, token string) *REST {
	return &REST{BaseURL: strings.TrimRight(baseURL, "/"), Token: token, HTTP: &http.Client{Timeout: 20 * time.Second}}
}

func (r *REST) post(ctx context.Context, path string, body any, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.BaseURL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+r.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("home assistant %s: HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// CallService calls domain.service with data.
func (r *REST) CallService(ctx context.Context, domain, service string, data map[string]any) error {
	return r.post(ctx, "/api/services/"+domain+"/"+service, data, nil)
}

// FireEvent fires a custom event (for automations).
func (r *REST) FireEvent(ctx context.Context, eventType string, data map[string]any) error {
	return r.post(ctx, "/api/events/"+eventType, data, nil)
}

// Notify calls a notify service such as "notify.mobile_app_pixel".
func (r *REST) Notify(ctx context.Context, service, title, message string, data map[string]any) error {
	domain, name, ok := strings.Cut(service, ".")
	if !ok {
		domain, name = "notify", service
	}
	body := map[string]any{"title": title, "message": message}
	if len(data) > 0 {
		body["data"] = data
	}
	return r.post(ctx, "/api/services/"+domain+"/"+name, body, nil)
}

// TodoItem is an item of an HA to-do list.
type TodoItem struct {
	UID         string `json:"uid"`
	Summary     string `json:"summary"`
	Status      string `json:"status"` // needs_action, completed
	Description string `json:"description,omitempty"`
}

// TodoItems returns all items of a to-do entity.
func (r *REST) TodoItems(ctx context.Context, entity string) ([]TodoItem, error) {
	var resp struct {
		ServiceResponse map[string]struct {
			Items []TodoItem `json:"items"`
		} `json:"service_response"`
	}
	err := r.post(ctx, "/api/services/todo/get_items?return_response", map[string]any{
		"entity_id": entity, "status": []string{"needs_action", "completed"},
	}, &resp)
	if err != nil {
		return nil, err
	}
	list, ok := resp.ServiceResponse[entity]
	if !ok {
		return nil, fmt.Errorf("home assistant: no to-do list %s", entity)
	}
	return list.Items, nil
}

func (r *REST) TodoAdd(ctx context.Context, entity, summary, description string) error {
	data := map[string]any{"entity_id": entity, "item": summary}
	if description != "" {
		data["description"] = description
	}
	return r.CallService(ctx, "todo", "add_item", data)
}

// TodoUpdate changes an item (by uid or summary). Empty fields are left.
func (r *REST) TodoUpdate(ctx context.Context, entity, item, rename, status, description string) error {
	data := map[string]any{"entity_id": entity, "item": item}
	if rename != "" {
		data["rename"] = rename
	}
	if status != "" {
		data["status"] = status
	}
	if description != "" {
		data["description"] = description
	}
	return r.CallService(ctx, "todo", "update_item", data)
}

func (r *REST) TodoRemove(ctx context.Context, entity string, items ...string) error {
	return r.CallService(ctx, "todo", "remove_item", map[string]any{"entity_id": entity, "item": items})
}
