package handlers

// link.resolve (port group B item 15): cross-service link ->
// canonical Deezer (kind, id) + matched title/artist, via
// resolver.ResolveLink (music-bot metadata/resolver.py port).
// The core's /resolve command renders it; /play of the same link
// goes through the Tidal/Apple/Shazam metadata lanes directly.

import (
	"context"
	"strings"

	"parlay/backend-go/internal/resolver"
	"parlay/backend-go/internal/uds"
)

func (h *Handlers) linkResolve(ctx context.Context, req uds.Request) (any, error) {
	var body struct {
		URL string `json:"url"`
	}
	if err := decodePayload(req, &body); err != nil {
		return nil, errBadRequest("bad link.resolve request: %v", err)
	}
	if strings.TrimSpace(body.URL) == "" {
		return nil, errBadRequest("url is required")
	}
	c, err := resolver.ResolveLink(ctx, strings.TrimSpace(body.URL))
	if err != nil {
		return nil, errEngineUnavailable("%v", err)
	}
	return map[string]any{
		"kind": c.Kind, "deezer_id": c.DeezerID,
		"deezer_url": c.DeezerURL(),
		"title":      c.Title, "artist": c.Artist,
		"source": c.Source, "url": c.URL,
	}, nil
}
