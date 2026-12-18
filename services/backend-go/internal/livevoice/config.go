package livevoice

import (
	"strconv"
	"strings"
	"time"
)

// EnvConfig is the live-voice configuration, from the
// environment only. Credentials are never hardcoded, never
// logged, and never returned over IPC (status reports only
// whether each leg is configured).
//
//	GEMINI_LIVE_TOKEN_URL   mint endpoint for the ephemeral
//	                        live-token transport (primary)
//	GEMINI_LIVE_TOKEN_TTL   token cache TTL seconds (default
//	                        1500, Parlay's GEMINI_LIVE_TOKEN_TTL)
//	GEMINI_LIVE_TOKEN_WARMUP_URL / _USER_AGENT / _REFERER
//	                        mint-endpoint browser-header overrides
//	GEMINI_API_KEY          API-key transport (fallback)
//	GOOGLE_API_KEY          alias, used when GEMINI_API_KEY is
//	                        unset (the google-genai convention)
//	GEMINI_LIVE_MODEL       model override (default
//	                        DefaultModel). Deliberately NOT
//	                        GEMINI_MODEL: that name already
//	                        configures the Spotify classifier
//	                        model in this backend, and a
//	                        text model would break Live.
//	GEMINI_LIVE_TRANSPORT   default preference auto|token|apikey
//
// Dead Parlay config is not carried: GEMINI_VOICE /
// GEMINI_PERSONA were parsed but never read there; voice and
// persona are the per-chat template pick (livevoice.persona),
// persisted in the store.
type EnvConfig struct {
	TokenURL       string
	TokenTTL       time.Duration
	APIKey         string
	Model          string
	TransportPref  string
}

// LoadEnvConfig reads the live-voice env. fileAPIKey is the
// parlay.toml [backend] gemini_api_key value (local-dev form);
// env wins over it, matching the backend config precedence.
func LoadEnvConfig(fileAPIKey string) EnvConfig {
	cfg := EnvConfig{
		TokenURL:      envOrEmpty("GEMINI_LIVE_TOKEN_URL"),
		TokenTTL:      DefaultTokenTTL,
		Model:         envOrEmpty("GEMINI_LIVE_MODEL"),
		TransportPref: strings.ToLower(envOrEmpty("GEMINI_LIVE_TRANSPORT")),
	}
	if ttl := envOrEmpty("GEMINI_LIVE_TOKEN_TTL"); ttl != "" {
		if secs, err := strconv.ParseFloat(ttl, 64); err == nil && secs > 0 {
			cfg.TokenTTL = time.Duration(secs * float64(time.Second))
		}
	}
	cfg.APIKey = envOrEmpty("GEMINI_API_KEY")
	if cfg.APIKey == "" {
		cfg.APIKey = envOrEmpty("GOOGLE_API_KEY")
	}
	if cfg.APIKey == "" {
		cfg.APIKey = strings.TrimSpace(fileAPIKey)
	}
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}
	switch cfg.TransportPref {
	case TransportToken, TransportAPIKey:
	default:
		cfg.TransportPref = TransportAuto
	}
	return cfg
}

// TokenConfigured reports whether the live-token leg has a mint
// endpoint.
func (c EnvConfig) TokenConfigured() bool { return c.TokenURL != "" }

// APIKeyConfigured reports whether the API-key leg has a key.
func (c EnvConfig) APIKeyConfigured() bool { return c.APIKey != "" }

// Configured reports whether at least one transport can open.
func (c EnvConfig) Configured() bool {
	return c.TokenConfigured() || c.APIKeyConfigured()
}

