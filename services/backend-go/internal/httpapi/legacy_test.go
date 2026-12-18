package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"parlay/backend-go/internal/model"
)

func TestLegacyOperatorPolicy(t *testing.T) {
	for _, test := range []struct {
		name, key, header string
		want              int
	}{
		{"disabled", "", "", 404}, {"no operator credential", testOperatorKey, "", 401}, {"local operator", testOperatorKey, "Bearer " + testOperatorKey, 204},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = "127.0.0.1:8080"
			r.Header.Set("Authorization", test.header)
			w := httptest.NewRecorder()
			legacyOperator(test.key)(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })(w, r)
			if w.Code != test.want {
				t.Errorf("got %d want %d", w.Code, test.want)
			}
		})
	}
}
func TestLegacyMetadataIsDisplayOnly(t *testing.T) {
	track := model.Track{ID: "radio:fixture", Title: "https://example.invalid/private-media", Source: "radio", StreamURL: "https://example.invalid/private-media", VideoFile: "/example/file", ThumbnailPath: "/example/art", IsLive: true}
	q := []model.QueueItem{{Track: track}}
	for _, m := range []map[string]any{{"now_playing": model.NowPlaying{Track: &track, StreamURL: track.StreamURL, Queue: q}}, {"queue": q}} {
		w := httptest.NewRecorder()
		writeLegacyResponse(w, m)
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, "Live stream") {
			t.Fatal("displayable live metadata missing")
		}
		for _, internal := range []string{"private-media", "stream_url", "/example", "thumbnail_path", "video_file"} {
			if strings.Contains(body, internal) {
				t.Errorf("internal metadata field %q escaped", internal)
			}
		}
	}
}
