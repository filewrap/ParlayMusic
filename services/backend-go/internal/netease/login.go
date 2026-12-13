package netease

// QR re-login actions + MUSIC_U cookie watcher (port group B
// item 11; sources: Music163bot-Go internal/bot/handlers_login.go,
// startup_login.go, cookie_watch.go).
//
// Flow: core /nelogin (sudo) -> netease.login.qr returns the QR
// PNG (base64) + unikey + expiry; core sends the photo and polls
// netease.login.poll once a second (handlers_login pollQRLogin:
// 1s ticker, ~3min QR validity, 802 nickname kept for 803). On
// 803 the backend installs the fresh MUSIC_U live, persists it in
// the store (0600 db; Music163 writes it back to its config file
// — Parlay's config is operator-owned, so the store is the
// write-back), and resumes the watcher.
//
// Watcher (cookie_watch.go): every 10 minutes, if a MUSIC_U is
// configured, check login status. Network error != cookie dead
// (never pause on transport failure). Dead cookie -> cookieOK
// flips false, admins are warned via a NetEaseCookie event (core
// DMs sudoers) and re-warned every 10 minutes until a QR
// re-login resumes. Deviation from Music163, stated plainly:
// Parlay does not hard-pause NetEase downloads on a dead cookie,
// because its anonymous/mirror ladder still serves tracks —
// downloads degrade to anonymous quality and the response
// reports cookie_ok=false instead of failing.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"

	"parlay/backend-go/internal/resolver/netease"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

const (
	cookieCheckInterval = 10 * time.Minute
	cookieWarnInterval  = 10 * time.Minute
	// loginQRValidity is the countdown shown to the admin; the
	// server's 800 expired signal is authoritative
	// (handlers_login.go loginQRValidity).
	loginQRValidity = 3 * time.Minute
	musicUStoreKey  = "music_u"
)

// restoreMusicU installs a QR-login MUSIC_U persisted by an
// earlier session, when no env/config cookie is configured.
// Env/config wins: an operator-set cookie is never overridden by
// a stored one.
func (s *Service) restoreMusicU() {
	if s.netease == nil || s.deps == nil || s.deps.Store == nil {
		return
	}
	if s.netease.AuthMode() == "music_u" {
		return
	}
	raw, found, err := s.deps.Store.KVGet(store.BucketNetEaseAuth, musicUStoreKey)
	if err != nil || !found || len(raw) == 0 {
		return
	}
	s.netease.SetMusicU(string(raw))
	log.Printf("netease: restored QR-login MUSIC_U from store")
}

// persistMusicU stores the fresh cookie for restart survival.
// Failure is reported to the caller as a note (finishLogin shape:
// login still took effect, restart will lose it).
func (s *Service) persistMusicU(musicU string) string {
	if s.deps == nil || s.deps.Store == nil {
		return "store unavailable: login active until restart"
	}
	if err := s.deps.Store.KVPut(store.BucketNetEaseAuth, musicUStoreKey, []byte(musicU)); err != nil {
		log.Printf("netease: persist MUSIC_U failed: %v", err)
		return "could not persist login (" + err.Error() + "): active until restart"
	}
	return ""
}

// handleLoginQR mints a QR-login key + PNG (handlers_login.go
// handleLogin: qrcode.Encode(content, High, 512)).
func (s *Service) handleLoginQR(_ context.Context, _ uds.Request) (any, error) {
	if s.netease == nil {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, "NetEase resolver not configured")
	}
	if !s.loginMu.TryLock() {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "a NetEase QR login is already in progress")
	}
	defer s.loginMu.Unlock()
	key, err := s.netease.QRLoginKey()
	if err != nil {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, fmt.Sprintf("NetEase QR key failed: %v", err))
	}
	png, err := qrcode.Encode(netease.QRLoginContent(key), qrcode.High, 512)
	if err != nil {
		return nil, uds.NewHandlerError(uds.ErrInternal, fmt.Sprintf("QR encode failed: %v", err))
	}
	return map[string]any{
		"unikey":         key,
		"qr_url":         netease.QRLoginContent(key),
		"qr_png_base64":  base64.StdEncoding.EncodeToString(png),
		"expires_in_sec": int(loginQRValidity / time.Second),
	}, nil
}

// handleLoginPoll checks one QR key once. The core polls at 1s
// and renders scanned/expired/success; on success the backend
// has already installed + persisted the cookie.
func (s *Service) handleLoginPoll(_ context.Context, req uds.Request) (any, error) {
	var body struct {
		Unikey string `json:"unikey"`
	}
	if len(req.Payload) > 0 {
		if err := json.Unmarshal(req.Payload, &body); err != nil {
			return nil, uds.NewHandlerError(uds.ErrBadRequest, fmt.Sprintf("bad netease.login.poll request: %v", err))
		}
	}
	if strings.TrimSpace(body.Unikey) == "" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "unikey is required")
	}
	if s.netease == nil {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, "NetEase resolver not configured")
	}
	status, nickname, musicU, err := s.netease.CheckQRLogin(strings.TrimSpace(body.Unikey))
	if err != nil {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, fmt.Sprintf("NetEase QR check failed: %v", err))
	}
	out := map[string]any{"status": int(status), "nickname": nickname}
	if status == netease.QRSuccess {
		s.netease.SetMusicU(musicU)
		note := s.persistMusicU(musicU)
		s.resumeDownloads(context.Background())
		log.Printf("netease: QR login succeeded for %s", nickname)
		out["logged_in"] = true
		if note != "" {
			out["note"] = note
		}
	}
	return out, nil
}

// handleLoginStatus reports auth mode + live validity + watcher
// state (real /status provider health, items 11/12).
func (s *Service) handleLoginStatus(_ context.Context, _ uds.Request) (any, error) {
	if s.netease == nil {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, "NetEase resolver not configured")
	}
	out := map[string]any{
		"auth":      s.netease.AuthMode(),
		"cookie_ok": s.cookieOK.Load(),
	}
	if s.netease.AuthMode() == "music_u" {
		valid, nickname, err := s.netease.LoginStatus()
		if err != nil {
			out["valid"] = false
			out["error"] = err.Error()
		} else {
			out["valid"] = valid
			out["nickname"] = nickname
		}
	} else {
		out["valid"] = false
	}
	return out, nil
}

// watchCookie is cookie_watch.go watchCookie: 10-minute checks,
// transport errors ignored, dead cookie pauses (warns) once.
func (s *Service) watchCookie(ctx context.Context) {
	ticker := time.NewTicker(cookieCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.checkCookieOnce(ctx)
		}
	}
}

func (s *Service) checkCookieOnce(ctx context.Context) {
	if s.netease == nil || s.netease.AuthMode() != "music_u" {
		return
	}
	valid, _, err := s.netease.LoginStatus()
	if err != nil {
		return // network error is not a dead cookie
	}
	if !valid {
		s.pauseDownloads(ctx)
	}
}

// pauseDownloads flips cookieOK false once and starts the
// 10-minute admin re-warning loop (cookie_watch.go
// pauseDownloads).
func (s *Service) pauseDownloads(ctx context.Context) {
	if !s.cookieOK.CompareAndSwap(true, false) {
		return
	}
	log.Printf("netease: MUSIC_U expired, logged-in downloads degraded to anonymous")
	s.notifyAdmins("expired", "NetEase MUSIC_U has expired. Logged-in quality is degraded to anonymous. Run /nelogin to scan a fresh QR code.")
	warnCtx, cancel := context.WithCancel(context.Background())
	s.warnMu.Lock()
	s.warnCancel = cancel
	s.warnMu.Unlock()
	go func() {
		ticker := time.NewTicker(cookieWarnInterval)
		defer ticker.Stop()
		for {
			select {
			case <-warnCtx.Done():
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !s.cookieOK.Load() {
					s.notifyAdmins("expired", "NetEase MUSIC_U is still expired. Run /nelogin to scan a fresh QR code.")
				}
			}
		}
	}()
}

// resumeDownloads clears the warning loop after a successful QR
// login and notifies admins only if they were warned
// (cookie_watch.go resumeDownloads).
func (s *Service) resumeDownloads(_ context.Context) {
	s.warnMu.Lock()
	warnCancel := s.warnCancel
	s.warnCancel = nil
	s.warnMu.Unlock()
	if warnCancel != nil {
		warnCancel()
	}
	resumed := s.cookieOK.CompareAndSwap(false, true)
	if warnCancel != nil && resumed {
		log.Printf("netease: MUSIC_U active again, logged-in downloads resumed")
		s.notifyAdmins("resumed", "NetEase MUSIC_U is active again. Logged-in downloads resumed.")
	}
}

// notifyAdmins emits the NetEaseCookie event; the core DMs
// sudoers (the backend has no Telegram surface of its own).
func (s *Service) notifyAdmins(state, text string) {
	if s.deps == nil || s.deps.Server == nil {
		return
	}
	s.deps.Server.Emit("NetEaseCookie", 0, map[string]any{
		"state": state,
		"text":  text,
	})
}
