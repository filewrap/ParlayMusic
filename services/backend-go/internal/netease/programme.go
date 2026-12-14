package netease

// programme.go — netease.programme (TODO1 group D, Music163
// programme/podcast): search DJ radios, list the top radio's
// programmes, render one text card for the core.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"parlay/backend-go/internal/uds"
)

func (s *Service) handleProgramme(_ context.Context, req uds.Request) (any, error) {
	var body struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(req.Payload, &body); err != nil ||
		strings.TrimSpace(body.Query) == "" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "query required")
	}
	if s.netease == nil {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable,
			"NetEase resolver not configured")
	}
	radios, programmes, err := s.netease.ProgrammeSearch(body.Query, body.Limit)
	if err != nil {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, err.Error())
	}
	if len(radios) == 0 {
		return map[string]any{"text": "No DJ radios/podcasts found for \"" +
			body.Query + "\"."}, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Podcasts for %q:\n", body.Query)
	for i, r := range radios {
		fmt.Fprintf(&b, "%d. %s", i+1, r.Name)
		if r.DJ != "" {
			fmt.Fprintf(&b, " — %s", r.DJ)
		}
		b.WriteString("\n")
	}
	if len(programmes) > 0 {
		fmt.Fprintf(&b, "\nLatest programmes of %s:\n", radios[0].Name)
		for _, p := range programmes {
			fmt.Fprintf(&b, "• %s (%d:%02d)\n%s\n", p.Name,
				p.DurationSec/60, p.DurationSec%60, p.URL)
		}
	}
	return map[string]any{
		"text": b.String(), "radios": radios, "programmes": programmes,
	}, nil
}
