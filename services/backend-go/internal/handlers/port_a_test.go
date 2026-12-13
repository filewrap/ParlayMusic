package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Item 2: premature-EOF decision + heal budget.
func TestPrematureEOF(t *testing.T) {
	cases := []struct {
		pos, dur int64
		want     bool
	}{
		{30, 240, true},   // died 210s early
		{238, 240, false}, // natural finish within tolerance
		{235, 240, false}, // exactly at tolerance edge: 235+5 !< 240
		{234, 240, true},
		{30, 0, false}, // radio/live: no duration, never heal
		{0, 240, true},
	}
	for _, c := range cases {
		if got := prematureEOF(c.pos, c.dur); got != c.want {
			t.Errorf("prematureEOF(%d,%d)=%v want %v", c.pos, c.dur, got, c.want)
		}
	}
}

func TestHealBudget(t *testing.T) {
	h := &Handlers{heal: map[int64]healState{}}
	now := time.Now()
	for i := 0; i < healBudget; i++ {
		if !h.healBudgetSpend(1, "track-a", now) {
			t.Fatalf("heal %d within budget refused", i+1)
		}
	}
	if h.healBudgetSpend(1, "track-a", now) {
		t.Fatal("heal past budget allowed")
	}
	// A different track gets a fresh budget.
	if !h.healBudgetSpend(1, "track-b", now) {
		t.Fatal("new track inherited spent budget")
	}
	// Same track after the window: fresh budget.
	if !h.healBudgetSpend(1, "track-b", now.Add(healWindow+time.Second)) {
		t.Fatal("expired window did not reset budget")
	}
	// Other chat is independent.
	if !h.healBudgetSpend(2, "track-a", now) {
		t.Fatal("other chat blocked by chat 1 budget")
	}
}

// Item 4: real speedtest against a local server (measured, not
// hardcoded): download bytes and upload acceptance are real.
func TestRunSpeedtestMeasured(t *testing.T) {
	var upBytes int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/__down":
			buf := make([]byte, 1<<20)
			for i := 0; i < 4; i++ {
				_, _ = w.Write(buf)
			}
		case "/__up":
			n, _ := readAllCount(r)
			upBytes = n
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	res, err := runSpeedtest(context.Background(), srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("runSpeedtest: %v", err)
	}
	if res.DownMbps <= 0 {
		t.Fatalf("down_mbps=%v, want measured > 0", res.DownMbps)
	}
	if !res.UpOK || res.UpMbps <= 0 {
		t.Fatalf("up_ok=%v up_mbps=%v, want measured upload", res.UpOK, res.UpMbps)
	}
	if upBytes != speedtestUpBytes {
		t.Fatalf("server received %d upload bytes, want %d", upBytes, speedtestUpBytes)
	}
	if res.PingMs < 0 {
		t.Fatalf("ping_ms=%v", res.PingMs)
	}
}

func TestRunSpeedtestDownloadFailureIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	if _, err := runSpeedtest(context.Background(), srv.URL, srv.Client()); err == nil {
		t.Fatal("failed download probe must error, never report invented numbers")
	}
}

func readAllCount(r *http.Request) (int64, error) {
	buf := make([]byte, 64<<10)
	var total int64
	for {
		n, err := r.Body.Read(buf)
		total += int64(n)
		if err != nil {
			return total, nil
		}
	}
}
