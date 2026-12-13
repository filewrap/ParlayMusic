package search

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"parlay/backend-go/internal/uds"
)

// Check-again (item 20): a still-processing lemonic track must
// error with the exact wording the core matches to offer the
// Check Again button.
func TestLemonicNotAvailableYetWording(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/gone") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer api.Close()
	c := NewLemonicClientWithBase(api.URL, "")
	for _, id := range []string{"gone", "empty"} {
		_, _, err := c.RawTrack(context.Background(), id)
		if err == nil || !strings.Contains(err.Error(), "not available yet") ||
			!strings.Contains(err.Error(), "still be processing") {
			t.Fatalf("id %s: err=%v", id, err)
		}
	}
}

// Typed modes ride search.query (item 19/24): unknown type is a
// bad request, album search returns collections.
func TestTypedQueryUnknownType(t *testing.T) {
	svc := NewServiceWithLemonic(nil, nil, nil)
	_, err := svc.handleQuery(context.Background(), uds.Request{
		Payload: json.RawMessage(`{"type":"bogus","query":"x"}`),
	})
	if err == nil || !strings.Contains(err.Error(), "unknown search type") {
		t.Fatalf("err=%v", err)
	}
}
