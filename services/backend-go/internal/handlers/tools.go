package handlers

// tools.speedtest — the real /speedtest backend action (port group
// A item 4). The core has no HTTPS client and spawning curl from it
// is prohibited (FINAL-ARCHITECTURE.md §1.2.3), so the probe lives
// here, in the backend that already owns the network.
//
// Source shape: NoxBeats Bad/cmd/bot_tools.cpp run_speedtest —
// Cloudflare's speed endpoints, 25 MB down / 8 MB up, ping from
// time-to-first-byte. ArcMusic's speedtest-go variant measures the
// same three numbers against speedtest.net servers; the Cloudflare
// shape needs no extra dependency. TinaMusic's hardcoded numbers
// are explicitly not ported: every number here is measured, and a
// failed probe is an honest error, never a plausible figure.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"parlay/backend-go/internal/uds"
)

// speedtestBase is the Cloudflare speed endpoint base. A var so
// tests can point it at a local httptest server.
var speedtestBase = "https://speed.cloudflare.com"

const (
	speedtestDownBytes = 25_000_000 // NoxBeats __down?bytes=25000000
	speedtestUpBytes   = 8 << 20    // NoxBeats 8 MiB upload body
	speedtestTimeout   = 40 * time.Second
)

type speedtestResult struct {
	DownMbps float64 `json:"down_mbps"`
	UpMbps   float64 `json:"up_mbps"`
	UpOK     bool    `json:"up_ok"`
	PingMs   float64 `json:"ping_ms"`
}

// runSpeedtest measures download, upload and ping against base.
// Download failure fails the whole test (NoxBeats rule); upload
// failure still reports the measured download + ping with
// up_ok=false so the core can say exactly what failed.
func runSpeedtest(ctx context.Context, base string, client *http.Client) (speedtestResult, error) {
	if client == nil {
		client = &http.Client{}
	}
	downURL := fmt.Sprintf("%s/__down?bytes=%d", base, speedtestDownBytes)
	dctx, cancel := context.WithTimeout(ctx, speedtestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(dctx, http.MethodGet, downURL, nil)
	if err != nil {
		return speedtestResult{}, err
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return speedtestResult{}, fmt.Errorf("speedtest download probe failed: %w", err)
	}
	ping := time.Since(start)
	n, err := io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	elapsed := time.Since(start)
	if err != nil {
		return speedtestResult{}, fmt.Errorf("speedtest download probe failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK || n == 0 || elapsed <= 0 {
		return speedtestResult{}, fmt.Errorf("speedtest download probe failed: HTTP %d, %d bytes", resp.StatusCode, n)
	}
	res := speedtestResult{
		DownMbps: float64(n) * 8 / elapsed.Seconds() / 1e6,
		PingMs:   float64(ping.Microseconds()) / 1000,
	}

	uctx, ucancel := context.WithTimeout(ctx, speedtestTimeout)
	defer ucancel()
	body := &zeroReader{remaining: speedtestUpBytes}
	ureq, err := http.NewRequestWithContext(uctx, http.MethodPost, base+"/__up", body)
	if err != nil {
		return res, nil
	}
	ureq.ContentLength = speedtestUpBytes
	ustart := time.Now()
	uresp, err := client.Do(ureq)
	if err != nil {
		return res, nil
	}
	_, _ = io.Copy(io.Discard, uresp.Body)
	uresp.Body.Close()
	uelapsed := time.Since(ustart)
	if uresp.StatusCode == http.StatusOK && uelapsed > 0 {
		res.UpMbps = float64(speedtestUpBytes) * 8 / uelapsed.Seconds() / 1e6
		res.UpOK = true
	}
	return res, nil
}

// zeroReader yields remaining zero bytes without allocating the
// 8 MiB upload body (NoxBeats writes it to a temp file; the shape
// is the same zeros on the wire).
type zeroReader struct{ remaining int64 }

func (z *zeroReader) Read(p []byte) (int, error) {
	if z.remaining <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > z.remaining {
		n = z.remaining
	}
	for i := range p[:n] {
		p[i] = 0
	}
	z.remaining -= n
	return int(n), nil
}

// toolsSpeedtest runs the probe and returns the measured numbers.
// Sudo gating is the core's route table (Perm::Sudo), same as every
// other backend action the core fronts.
func (h *Handlers) toolsSpeedtest(ctx context.Context, req uds.Request) (any, error) {
	res, err := runSpeedtest(ctx, speedtestBase, nil)
	if err != nil {
		return nil, errEngineUnavailable("%v", err)
	}
	return map[string]any{
		"down_mbps": res.DownMbps,
		"up_mbps":   res.UpMbps,
		"up_ok":     res.UpOK,
		"ping_ms":   res.PingMs,
	}, nil
}
