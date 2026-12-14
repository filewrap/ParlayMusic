package search

import (
	"testing"

	"parlay/backend-go/internal/model"
)

func TestDedupeRankTracks(t *testing.T) {
	in := []model.Track{
		{ID: "yt1", Title: "Gerua (Live)", Artist: "Arijit Singh", Source: "youtube", DurationSec: 320},
		{ID: "js1", Title: "Gerua", Artist: "Arijit Singh", Source: "jiosaavn", DurationSec: 300},
		{ID: "dz1", Title: "Gerua", Artist: "Arijit Singh", Source: "deezer", DurationSec: 301},
		{ID: "yt2", Title: "Other Song", Artist: "Someone", Source: "youtube", DurationSec: 200},
	}
	out := dedupeRankTracks("Gerua Arijit Singh", in)
	gerua := 0
	for _, tr := range out {
		if tr.Title == "Gerua" {
			gerua++
		}
	}
	if gerua != 1 {
		t.Fatalf("same recording appears %d times: %+v", gerua, out)
	}
	if out[0].Title != "Gerua" {
		t.Fatalf("exact match not first: %+v", out)
	}
}
