package model

import (
	"net/url"
	"strings"
)

// PublicTrackURL is a displayable landing-page link. Stream URLs, local library
// addresses and tracking/auth query parameters do not belong in recommendations.
func PublicTrackURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return ""
	}
	switch strings.ToLower(u.Hostname()) {
	case "soundcloud.com", "www.soundcloud.com":
		// The third segment in a private share link can itself be an access token.
		if len(strings.Split(strings.Trim(u.Path, "/"), "/")) != 2 {
			return ""
		}
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	case "youtu.be", "open.spotify.com", "music.apple.com", "www.deezer.com", "jiosaavn.com", "www.jiosaavn.com":
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	case "youtube.com", "www.youtube.com", "music.youtube.com":
		if u.Path == "/watch" && u.Query().Get("v") != "" {
			return "https://www.youtube.com/watch?v=" + url.QueryEscape(u.Query().Get("v"))
		}
	}
	return ""
}
