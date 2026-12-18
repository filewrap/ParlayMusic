package httpapi

// miniapp_chat.go — TODO1-D MiniApp full chat/members/admin/DM
// (Parvati webapp.rs chat client). The MiniApp user is already
// initData-authenticated by the gateway; this proxies the op to
// the core's token-gated POST /v1/chat/<op> (the core owns the
// TDLib bot session), injecting the authenticated user_id so a
// client cannot impersonate another user for admin checks.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"parlay/backend-go/internal/listenroom"
)

var chatOps = map[string]bool{
	"history": true, "send": true, "delete": true, "react": true,
	"read": true, "members": true, "ban": true, "unban": true,
	"dm": true,
}

func (g *gatewayState) handleMiniAppChat(w http.ResponseWriter,
	r *http.Request, _ string, user listenroom.User, _ float64) {
	op := r.PathValue("op")
	if !chatOps[op] {
		gatewayError(w, http.StatusNotFound, "unknown_chat_op",
			"unknown chat op", nil)
		return
	}
	var body map[string]any
	if !readBody(w, r, &body) {
		return
	}
	if body == nil {
		body = map[string]any{}
	}
	body["user_id"] = user.ID // authenticated identity wins
	raw, _ := json.Marshal(body)

	coreURL := strings.TrimRight(os.Getenv("PARLAY_CORE_URL"), "/")
	if coreURL == "" {
		coreURL = "http://127.0.0.1:8080"
	}
	req, err := http.NewRequestWithContext(r.Context(),
		http.MethodPost, coreURL+"/v1/chat/"+op, bytes.NewReader(raw))
	if err != nil {
		gatewayError(w, http.StatusInternalServerError, "chat_proxy",
			err.Error(), nil)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	tok := os.Getenv("PARLAY_TOKEN")
	if tok == "" {
		gatewayError(w, http.StatusServiceUnavailable, "chat_disabled",
			"chat bridge is not configured", nil)
		return
	}
	req.Header.Set("X-Parlay-Token", tok)
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // never forward the internal token
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		gatewayError(w, http.StatusBadGateway, "core_unreachable",
			"core chat API unreachable", nil)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || (resp.StatusCode >= 300 && resp.StatusCode < 400) {
		gatewayError(w, http.StatusBadGateway, "chat_proxy", "invalid response from core chat API", nil)
		return
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(data) > 1<<20 || !json.Valid(data) {
		gatewayError(w, http.StatusBadGateway, "chat_proxy", "invalid response from core chat API", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}
