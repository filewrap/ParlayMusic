package netease

// QR login + login-status check (port group B item 11; source:
// XiaoMengXinX/Music163bot-Go internal/netease/qrlogin.go, which
// wraps Music163Api-Go GetQrUnikey/CheckQrLogin/GetLoginStatus).
// The endpoints are the standard weapi ones every NetEase client
// uses:
//
//	POST /weapi/login/qrcode/unikey        {type:1}      -> {unikey}
//	POST /weapi/login/qrcode/client/login  {key,type:1}  -> code
//	     800 expired / 801 waiting / 802 scanned / 803 success
//	     (803 carries the fresh MUSIC_U in Set-Cookie)
//	POST /weapi/w/nuser/account/get        {}            -> profile
//
// QR key/check are anonymous (no MUSIC_U sent); the cookie value
// is never logged.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// QRLoginStatus is the NetEase QR-login state code.
type QRLoginStatus int

const (
	QRExpired QRLoginStatus = 800 // QR code expired
	QRWaiting QRLoginStatus = 801 // waiting for scan
	QRScanned QRLoginStatus = 802 // scanned, waiting for confirm
	QRSuccess QRLoginStatus = 803 // login succeeded
)

// CreateQRLoginKey requests a fresh QR-login unikey (anonymous).
func (c *Client) CreateQRLoginKey() (string, error) {
	body, _, err := c.weapiPostRaw("/login/qrcode/unikey", `{"type":1}`, true)
	if err != nil {
		return "", err
	}
	var res struct {
		Unikey string `json:"unikey"`
		Code   int    `json:"code"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return "", fmt.Errorf("netease qr unikey decode: %w", err)
	}
	if res.Unikey == "" {
		return "", fmt.Errorf("netease qr unikey empty (code %d)", res.Code)
	}
	return res.Unikey, nil
}

// QRLoginContent is the URL the QR code encodes
// (Music163bot-Go QRLoginContent).
func QRLoginContent(unikey string) string {
	return "https://music.163.com/login?codekey=" + unikey
}

// CheckQRLogin polls one QR-login key (anonymous). On QRSuccess
// the fresh MUSIC_U is returned (extracted from Set-Cookie); the
// caller installs it with SetMusicU and persists it.
func (c *Client) CheckQRLogin(key string) (status QRLoginStatus, nickname, musicU string, err error) {
	payload, _ := json.Marshal(map[string]any{"key": key, "type": 1})
	body, header, err := c.weapiPostRaw("/login/qrcode/client/login", string(payload), true)
	if err != nil {
		return 0, "", "", err
	}
	var res struct {
		Code     int    `json:"code"`
		Nickname string `json:"nickname"`
		Message  string `json:"message"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return 0, "", "", fmt.Errorf("netease qr check decode: %w", err)
	}
	switch QRLoginStatus(res.Code) {
	case QRExpired, QRWaiting:
		return QRLoginStatus(res.Code), "", "", nil
	case QRScanned:
		return QRScanned, res.Nickname, "", nil
	case QRSuccess:
		musicU := extractMUSICU(header)
		if musicU == "" {
			return 0, "", "", fmt.Errorf("netease qr login succeeded but no MUSIC_U in Set-Cookie")
		}
		return QRSuccess, res.Nickname, musicU, nil
	}
	return 0, "", "", fmt.Errorf("netease qr login unknown status %d: %s", res.Code, res.Message)
}

// extractMUSICU pulls the MUSIC_U value out of Set-Cookie headers
// (Music163bot-Go extractMUSICU).
func extractMUSICU(header http.Header) string {
	for _, cookie := range header.Values("Set-Cookie") {
		first := strings.SplitN(cookie, ";", 2)[0]
		if name, value, ok := strings.Cut(strings.TrimSpace(first), "="); ok && name == "MUSIC_U" {
			return value
		}
	}
	return ""
}

// LoginStatusValid reports whether the current MUSIC_U still maps
// to a logged-in account (Music163bot-Go LoginStatusValid: code
// 200 + a profile user id). A transport error is returned as err
// so the cookie watcher can tell "network down" from "cookie
// dead" and never pause on the former.
func (c *Client) LoginStatusValid() (bool, error) {
	valid, _, err := c.LoginStatus()
	return valid, err
}

// LoginStatus is LoginStatusValid plus the account nickname when
// logged in.
func (c *Client) LoginStatus() (valid bool, nickname string, err error) {
	if c.MusicU() == "" {
		return false, "", nil
	}
	var res struct {
		Code    int `json:"code"`
		Profile struct {
			UserID   int64  `json:"userId"`
			Nickname string `json:"nickname"`
		} `json:"profile"`
	}
	if err := c.weapiPost("/w/nuser/account/get", `{}`, &res); err != nil {
		return false, "", err
	}
	return res.Code == 200 && res.Profile.UserID != 0, res.Profile.Nickname, nil
}
