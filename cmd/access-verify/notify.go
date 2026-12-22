package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// botUsername is the replicas' TELEGRAM_BOT_USERNAME.
const botUsername = "arb_qa_bot"

// notifyEndpoints checks the notify API through two replicas. The binding
// tokens it is given join the leak scan's secrets.
func (h *harness) notifyEndpoints(ctx context.Context) (string, error) {
	a, err := h.member(ctx, "api", "bot")
	if err != nil {
		return "", err
	}
	b, err := h.member(ctx, "api", "bot")
	if err != nil {
		return "", err
	}
	plain, err := h.member(ctx)
	if err != nil {
		return "", err
	}
	reader, err := h.newKey(ctx, a, "read")
	if err != nil {
		return "", err
	}
	writer, err := h.newKey(ctx, a, "read", "settings")
	if err != nil {
		return "", err
	}

	const links = 5
	for range links {
		r, err := h.expect(ctx, 0, call{method: "POST", path: "/v1/telegram/binding", cookie: a.cookie}, http.StatusCreated)
		if err != nil {
			return "", err
		}
		var issued struct {
			Link string `json:"link"`
		}
		if err := json.Unmarshal(r.body, &issued); err != nil {
			return "", err
		}
		token, ok := strings.CutPrefix(issued.Link, "https://t.me/"+botUsername+"?start=")
		if !ok || !strings.HasPrefix(token, "arbt_") {
			return "", errors.New("the binding link has an unexpected form")
		}
		h.secret(token)
	}
	limited, err := h.expect(ctx, 0, call{method: "POST", path: "/v1/telegram/binding", cookie: a.cookie}, http.StatusTooManyRequests)
	if err != nil {
		return "", err
	}
	if limited.header.Get("Retry-After") == "" {
		return "", errors.New("429 without Retry-After")
	}

	rule := map[string]any{"preset_version": "demo-preset-1", "requested_quote": "100", "metric": "net_profit_quote", "threshold": "1.50"}
	r, err := h.expect(ctx, 0, call{method: "POST", path: "/v1/rules", key: writer.secret, body: rule}, http.StatusCreated)
	if err != nil {
		return "", err
	}
	var created struct {
		ID string `json:"rule_id"`
	}
	if err := json.Unmarshal(r.body, &created); err != nil {
		return "", err
	}
	own, unlink := "/v1/rules/"+created.ID, "/v1/admin/users/"+a.id+"/telegram"
	channel := func(id any) map[string]any { return map[string]any{"channel_chat_id": id} }
	checks := []struct {
		replica int
		c       call
		want    int
	}{
		{1, call{method: "POST", path: "/v1/telegram/binding"}, 401},
		{1, call{method: "POST", path: "/v1/telegram/binding", key: writer.secret}, 403},
		{1, call{method: "POST", path: "/v1/telegram/binding", cookie: plain.cookie}, 403},
		{1, call{method: "GET", path: "/v1/telegram/binding", cookie: a.cookie}, 200},
		{1, call{method: "GET", path: "/v1/rules", key: reader.secret}, 403},
		{1, call{method: "POST", path: "/v1/rules", key: reader.secret, body: rule}, 403},
		{1, call{method: "POST", path: "/v1/rules", cookie: plain.cookie, body: rule}, 403},
		{0, call{method: "PUT", path: own, cookie: b.cookie, body: rule}, 404},
		{1, call{method: "DELETE", path: own, cookie: b.cookie}, 404},
		{1, call{method: "PUT", path: own, cookie: a.cookie, body: rule}, 200},
		{1, call{method: "GET", path: "/v1/deliveries", key: writer.secret}, 200},
		{0, call{method: "GET", path: "/v1/admin/rules", cookie: a.cookie}, 403},
		{0, call{method: "GET", path: "/v1/admin/telegram/channel", cookie: a.cookie}, 403},
		{0, call{method: "PUT", path: "/v1/admin/telegram/channel", cookie: a.cookie, body: channel(-1001)}, 403},
		{0, call{method: "GET", path: "/v1/admin/telegram/members", cookie: a.cookie}, 403},
		{0, call{method: "GET", path: "/v1/admin/deliveries", key: writer.secret}, 403},
		{0, call{method: "DELETE", path: unlink, cookie: b.cookie}, 403},
		{1, call{method: "DELETE", path: unlink, cookie: h.adminCookie}, 204}, // ends the unused links
		{0, call{method: "DELETE", path: unlink, cookie: h.adminCookie}, 404},
		{0, call{method: "PUT", path: "/v1/admin/telegram/channel", cookie: h.adminCookie, body: channel(-1001)}, 200},
		{1, call{method: "PUT", path: "/v1/admin/telegram/channel", cookie: h.adminCookie, body: channel(nil)}, 200},
		{1, call{method: "GET", path: "/v1/admin/telegram/members", cookie: h.adminCookie}, 200},
		{0, call{method: "DELETE", path: own, cookie: a.cookie}, 204},
		{1, call{method: "DELETE", path: own, cookie: a.cookie}, 404},
	}
	for _, c := range checks {
		if _, err := h.expect(ctx, c.replica, c.c, c.want); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%d binding links issued, then 429; %d authorization checks", links, len(checks)), nil
}
