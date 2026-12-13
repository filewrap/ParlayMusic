// Real provider health for /status (port group C item 17:
// music-bot handlers.py /status + /provider). Every line is a
// checked fact: credential presence, a bounded live probe where a
// cheap one exists (slskd /application), and the ladder health
// memory (success/failure counts + last times). Nothing is reported
// "ok" on faith: a source with no probe and no recorded outcome
// says so.
package resolver

import (
	"context"
	"os"
	"strings"
	"time"
)

// ProviderStatus is one provider-health line.
type ProviderStatus struct {
	Source      string `json:"source"`
	Configured  bool   `json:"configured"`
	State       string `json:"state"` // ok|degraded|unconfigured|unreachable|unknown
	Detail      string `json:"detail,omitempty"`
	Successes   int64  `json:"successes,omitempty"`
	Failures    int64  `json:"failures,omitempty"`
	LastSuccess int64  `json:"last_success_unix,omitempty"`
	LastFailure int64  `json:"last_failure_unix,omitempty"`
}

// ProviderHealth reports every provider Parlay can use. The slskd
// probe is bounded to 3 s so /status never hangs on a dead daemon.
func (r *Registry) ProviderHealth(ctx context.Context) []ProviderStatus {
	r.loadHealth()
	healthOf := func(src Source) (succ, fail, lastSucc, lastFail int64) {
		r.healthMu.Lock()
		defer r.healthMu.Unlock()
		if h := r.health[src]; h != nil {
			return h.Successes, h.Failures, h.LastSuccess, h.LastFailure
		}
		return 0, 0, 0, 0
	}
	// stateFromHistory: last outcome wins; a failure inside the
	// ladder backoff window is degraded, older is unknown again.
	stateFromHistory := func(lastSucc, lastFail int64) string {
		switch {
		case lastSucc == 0 && lastFail == 0:
			return "unknown"
		case lastSucc >= lastFail:
			return "ok"
		case time.Since(time.Unix(lastFail, 0)) < sourceBackoff:
			return "degraded"
		default:
			return "unknown"
		}
	}
	mk := func(src Source, configured bool, state, detail string) ProviderStatus {
		succ, fail, ls, lf := healthOf(src)
		if state == "" {
			state = stateFromHistory(ls, lf)
		}
		return ProviderStatus{
			Source: string(src), Configured: configured, State: state,
			Detail: detail, Successes: succ, Failures: fail,
			LastSuccess: ls, LastFailure: lf,
		}
	}

	out := []ProviderStatus{}
	// Ladder sources with no credential gate.
	out = append(out, mk(SourceJioSaavn, true, "", ""))
	out = append(out, mk(SourceYouTube, true, "", ""))
	out = append(out, mk(SourceNetEase, true, "", ""))
	// Deezer: public search/preview always; full track needs ARL.
	if r.deezer != nil && r.deezer.arlConfigured() {
		out = append(out, mk(SourceDeezer, true, "", "full-track (ARL set)"))
	} else {
		out = append(out, mk(SourceDeezer, true, "", "search + 30s preview only (DEEZER_ARL unset)"))
	}
	// Spotify: metadata needs client credentials.
	if _, _, err := spotifyCreds(); err == nil {
		out = append(out, mk(SourceSpotify, true, "", ""))
	} else {
		out = append(out, mk(SourceSpotify, false, "unconfigured",
			"SPOTIFY_CLIENT_ID / SPOTIFY_CLIENT_SECRET unset"))
	}
	// Navidrome: server + user + password (config file or env).
	navConfigured := navidromeConfigured(r)
	if navConfigured {
		out = append(out, mk(SourceNavidrome, true, "", ""))
	} else {
		out = append(out, mk(SourceNavidrome, false, "unconfigured",
			"NAVIDROME_URL / NAVIDROME_USER / NAVIDROME_PASSWORD unset"))
	}
	// Soulseek: live probe — the one provider with a cheap health
	// endpoint. Any HTTP answer counts as the daemon being there.
	if r.soulseek != nil {
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		up := r.soulseek.slskdAvailable(probeCtx)
		cancel()
		if up {
			out = append(out, mk(SourceSoulseek, true, "ok",
				"slskd answering at "+r.soulseek.slskdBaseURL()))
		} else {
			out = append(out, mk(SourceSoulseek, true, "unreachable",
				"slskd not answering at "+r.soulseek.slskdBaseURL()))
		}
	}
	return out
}

func navidromeConfigured(r *Registry) bool {
	if r.navidrome != nil && r.navidrome.configured() {
		return true
	}
	return strings.TrimSpace(os.Getenv("NAVIDROME_URL")) != "" &&
		os.Getenv("NAVIDROME_USER") != "" &&
		os.Getenv("NAVIDROME_PASSWORD") != ""
}
