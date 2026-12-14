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
	if tok := os.Getenv("PARLAY_TOKEN"); tok != "" {
		req.Header.Set("X-Parlay-Token", tok)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		gatewayError(w, http.StatusBadGateway, "core_unreachable",
			"core chat API unreachable: "+err.Error(), nil)
		return
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}
