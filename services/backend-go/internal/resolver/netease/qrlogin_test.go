package netease

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func qrFixture(t *testing.T, checkCode int) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/weapi/login/qrcode/unikey", func(w http.ResponseWriter, r *http.Request) {
		if c := r.Header.Get("Cookie"); strings.Contains(c, "MUSIC_U") {
			t.Errorf("unikey must be anonymous, got Cookie %q", c)
		}
		fmt.Fprint(w, `{"unikey":"testkey123","code":200}`)
	})
	mux.HandleFunc("/weapi/login/qrcode/client/login", func(w http.ResponseWriter, r *http.Request) {
		if checkCode == 803 {
			w.Header().Add("Set-Cookie", "MUSIC_U=fresh-cookie-value; Path=/; HttpOnly")
			w.Header().Add("Set-Cookie", "__csrf=abc; Path=/")
		}
		fmt.Fprintf(w, `{"code":%d,"nickname":"Kailash"}`, checkCode)
	})
	mux.HandleFunc("/weapi/w/nuser/account/get", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "MUSIC_U=live-cookie") {
			fmt.Fprint(w, `{"code":301,"profile":null}`)
			return
		}
		fmt.Fprint(w, `{"code":200,"profile":{"userId":12345,"nickname":"Kailash"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := NewWithBase(srv.URL)
	c.SetMusicU("live-cookie")
	return c
}

func TestQRLoginFlow(t *testing.T) {
	c := qrFixture(t, 803)
	key, err := c.CreateQRLoginKey()
	if err != nil || key != "testkey123" {
		t.Fatalf("unikey: %q err=%v", key, err)
	}
	if got := QRLoginContent(key); got != "https://music.163.com/login?codekey=testkey123" {
		t.Fatalf("qr content: %s", got)
	}
	status, nick, musicU, err := c.CheckQRLogin(key)
	if err != nil || status != QRSuccess || nick != "Kailash" || musicU != "fresh-cookie-value" {
		t.Fatalf("check: %d %q %q err=%v", status, nick, musicU, err)
	}
}

func TestQRLoginStates(t *testing.T) {
	for _, code := range []int{800, 801, 802} {
		c := qrFixture(t, code)
		status, _, musicU, err := c.CheckQRLogin("k")
		if err != nil || int(status) != code || musicU != "" {
			t.Errorf("code %d: status=%d musicU=%q err=%v", code, status, musicU, err)
		}
	}
}

func TestLoginStatusValid(t *testing.T) {
	c := qrFixture(t, 801)
	valid, nick, err := c.LoginStatus()
	if err != nil || !valid || nick != "Kailash" {
		t.Fatalf("valid: %v %q err=%v", valid, nick, err)
	}
	c.SetMusicU("dead-cookie")
	valid, _, err = c.LoginStatus()
	if err != nil || valid {
		t.Fatalf("dead cookie: valid=%v err=%v", valid, err)
	}
	c.SetMusicU("")
	if v, err := c.LoginStatusValid(); err != nil || v {
		t.Fatalf("anonymous: valid=%v err=%v", v, err)
	}
	if c.AuthMode() != "anonymous" {
		t.Fatalf("auth mode after clear: %s", c.AuthMode())
	}
}
