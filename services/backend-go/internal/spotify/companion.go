// companion.go — rustify companion surfaces (TODO1 group D,
// auditB rustify tick/*.rs): skippage (replay within N days ->
// auto-skip verdict), magic playlist (play-once self-cleaning:
// a track played from the designated playlist is removed from it),
// profanity whitelist + notify/skip modes.
//
// Honest limits: actually skipping / removing needs the
// user-modify-playback-state + playlist-modify scopes; tokens
// minted before this change lack them, so the API call fails and
// the verdict is recorded only — /skippage etc. say re-login is
// needed. The poller attempts the call and never claims success
// it did not get.
package spotify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

type companionPrefs struct {
	SkippageDays    int              `json:"skippage_days"` // 0 = off
	MagicPlaylistID string           `json:"magic_playlist_id"`
	ProfanityMode   string           `json:"profanity_mode"` // skip|notify|off
	Whitelist       []string         `json:"whitelist"`
	Played          map[string]int64 `json:"played"`     // trackID -> unix
	MagicDone       map[string]bool  `json:"magic_done"` // playlist:track
	LastAction      string           `json:"last_action,omitempty"`
}

func (s *Service) loadPrefs(userID int64) companionPrefs {
	p := companionPrefs{ProfanityMode: "skip",
		Played: map[string]int64{}, MagicDone: map[string]bool{}}
	raw, ok, err := s.store.KVGet(store.BucketTodo1D,
		fmt.Sprintf("companion:%d", userID))
	if err == nil && ok {
		_ = json.Unmarshal(raw, &p)
	}
	if p.Played == nil {
		p.Played = map[string]int64{}
	}
	if p.MagicDone == nil {
		p.MagicDone = map[string]bool{}
	}
	if p.ProfanityMode == "" {
		p.ProfanityMode = "skip"
	}
	return p
}

func (s *Service) savePrefs(userID int64, p companionPrefs) {
	// Cap played history (skippage only needs recent plays).
	if len(p.Played) > 2000 {
		cutoff := time.Now().AddDate(0, 0, -90).Unix()
		for k, v := range p.Played {
			if v < cutoff {
				delete(p.Played, k)
			}
		}
	}
	raw, _ := json.Marshal(p)
	_ = s.store.KVPut(store.BucketTodo1D,
		fmt.Sprintf("companion:%d", userID), raw)
}

func (s *Service) profanityWhitelisted(userID int64, word string) bool {
	if userID == 0 || word == "" {
		return false
	}
	for _, w := range s.loadPrefs(userID).Whitelist {
		if strings.EqualFold(w, word) {
			return true
		}
	}
	return false
}

type companionArgs struct {
	UserID int64  `json:"user_id"`
	Args   string `json:"args"`
}

func textReply(text string) map[string]any {
	return map[string]any{"text": text}
}

const reloginNote = " Actually skipping/removing on Spotify needs " +
	"the playback/playlist modify scopes — log in again " +
	"(/spotify login) if your token predates this."

func (s *Service) handleSkippage(_ context.Context, req uds.Request) (any, error) {
	var body companionArgs
	if err := decodePayload(req, &body); err != nil {
		return nil, err
	}
	p := s.loadPrefs(body.UserID)
	a := strings.TrimSpace(strings.ToLower(body.Args))
	if a == "" {
		if p.SkippageDays == 0 {
			return textReply("Skippage is off. /skippage <days> turns " +
				"it on: a track replayed within that many days is " +
				"auto-skipped." + reloginNote), nil
		}
		return textReply(fmt.Sprintf(
			"Skippage on: replays within %d day(s) auto-skip. "+
				"/skippage off disables.", p.SkippageDays)), nil
	}
	if a == "off" {
		p.SkippageDays = 0
	} else if n, err := strconv.Atoi(a); err == nil && n >= 1 && n <= 365 {
		p.SkippageDays = n
	} else {
		return textReply("Usage: /skippage <days 1-365>|off"), nil
	}
	s.savePrefs(body.UserID, p)
	return textReply(fmt.Sprintf("Skippage set to %d day(s).",
		p.SkippageDays)), nil
}

func (s *Service) handleMagic(_ context.Context, req uds.Request) (any, error) {
	var body companionArgs
	if err := decodePayload(req, &body); err != nil {
		return nil, err
	}
	p := s.loadPrefs(body.UserID)
	a := strings.TrimSpace(body.Args)
	if a == "" {
		if p.MagicPlaylistID == "" {
			return textReply("Magic playlist is off. /magic <playlist " +
				"link or id> designates one: tracks played from it " +
				"are removed from it once (play-once)." + reloginNote), nil
		}
		return textReply("Magic playlist: " + p.MagicPlaylistID +
			" — tracks played from it are removed once. /magic off disables."), nil
	}
	if strings.EqualFold(a, "off") {
		p.MagicPlaylistID = ""
		p.MagicDone = map[string]bool{}
	} else {
		kind, id, err := parseSpotifyRef(a)
		if err != nil || kind != "playlist" {
			// Bare id form.
			if len(a) >= 10 && !strings.ContainsAny(a, " /") {
				p.MagicPlaylistID = a
			} else {
				return textReply("Usage: /magic <playlist link or id>|off"), nil
			}
		} else {
			p.MagicPlaylistID = id
		}
	}
	s.savePrefs(body.UserID, p)
	return textReply("Magic playlist set to " + p.MagicPlaylistID + "."), nil
}

func (s *Service) handleProfanity(_ context.Context, req uds.Request) (any, error) {
	var body companionArgs
	if err := decodePayload(req, &body); err != nil {
		return nil, err
	}
	p := s.loadPrefs(body.UserID)
	a := strings.TrimSpace(strings.ToLower(body.Args))
	switch a {
	case "":
		return textReply("Profanity mode: " + p.ProfanityMode +
			". /profanity skip|notify|off. Whitelisted words never " +
			"count: /addwhitelist <word>, /listwhitelist."), nil
	case "skip", "notify", "off":
		p.ProfanityMode = a
		s.savePrefs(body.UserID, p)
		return textReply("Profanity mode set to " + a + "."), nil
	default:
		return textReply("Usage: /profanity skip|notify|off"), nil
	}
}

func (s *Service) handleWhitelist(_ context.Context, req uds.Request) (any, error) {
	var body companionArgs
	if err := decodePayload(req, &body); err != nil {
		return nil, err
	}
	// Args carry the verb from the core command name mapping:
	// "add <word>" | "remove <word>" | "list".
	fields := strings.Fields(body.Args)
	p := s.loadPrefs(body.UserID)
	if len(fields) == 0 || fields[0] == "list" {
		if len(p.Whitelist) == 0 {
			return textReply("Profanity whitelist is empty. " +
				"/addwhitelist <word>"), nil
		}
		return textReply("Whitelisted words: " +
			strings.Join(p.Whitelist, ", ")), nil
	}
	if len(fields) < 2 {
		return textReply("Usage: /addwhitelist <word> · " +
			"/rmwhitelist <word> · /listwhitelist"), nil
	}
	word := strings.ToLower(fields[1])
	switch fields[0] {
	case "add":
		for _, w := range p.Whitelist {
			if w == word {
				return textReply(word + " is already whitelisted."), nil
			}
		}
		p.Whitelist = append(p.Whitelist, word)
	case "remove":
		out := p.Whitelist[:0]
		for _, w := range p.Whitelist {
			if w != word {
				out = append(out, w)
			}
		}
		p.Whitelist = out
	default:
		return textReply("Usage: /addwhitelist <word> · " +
			"/rmwhitelist <word> · /listwhitelist"), nil
	}
	s.savePrefs(body.UserID, p)
	return textReply("Whitelist updated: " +
		strings.Join(p.Whitelist, ", ")), nil
}

// companionOnTrack runs the rustify tick for one newly-started
// track: skippage verdict, magic-playlist removal, played record.
// Returns a skip reason ("" = no companion skip). API failures are
// recorded in LastAction, never claimed as done.
func (s *Service) companionOnTrack(ctx context.Context, userID int64,
	track model.Track, contextURI, accessToken string) string {
	p := s.loadPrefs(userID)
	now := time.Now().Unix()
	skipReason := ""
	if p.SkippageDays > 0 {
		if last, ok := p.Played[track.ID]; ok &&
			now-last < int64(p.SkippageDays)*86400 {
			skipReason = "skippage"
		}
	}
	// Magic: playing from the designated playlist removes the
	// track from it once.
	if p.MagicPlaylistID != "" &&
		contextURI == "spotify:playlist:"+p.MagicPlaylistID {
		key := p.MagicPlaylistID + ":" + track.ID
		if !p.MagicDone[key] {
			p.MagicDone[key] = true
			err := s.removeFromPlaylist(ctx, accessToken,
				p.MagicPlaylistID, track.ID)
			if err != nil {
				p.LastAction = "magic remove failed: " + err.Error()
			} else {
				p.LastAction = "magic removed " + track.ID
			}
		}
	}
	p.Played[track.ID] = now
	s.savePrefs(userID, p)
	return skipReason
}

func (s *Service) removeFromPlaylist(ctx context.Context, token,
	playlistID, trackID string) error {
	body, _ := json.Marshal(map[string]any{
		"tracks": []map[string]string{
			{"uri": "spotify:track:" + trackID}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		s.apiBase+"/v1/playlists/"+playlistID+"/tracks",
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("spotify returned HTTP %d (re-login for playlist-modify scope?)",
			resp.StatusCode)
	}
	return nil
}

// nextTrack attempts the real skip on the user's player.
func (s *Service) nextTrack(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.apiBase+"/v1/me/player/next", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("spotify returned HTTP %d (re-login for playback-modify scope?)",
			resp.StatusCode)
	}
	return nil
}
