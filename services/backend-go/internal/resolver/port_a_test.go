package resolver

import (
	"errors"
	"testing"
)

// Item 3: alternate-hit walk — blocked top hit falls to the next
// hit, cap 4, duplicates tried once.
func TestWalkAlternateHits(t *testing.T) {
	hits := []Track{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}, {ID: "e"}}
	var tried []string
	track, err := walkAlternateHits(hits, func(hit Track) (Track, error) {
		tried = append(tried, hit.ID)
		if hit.ID == "c" {
			return Track{ID: "c", StreamURL: "https://example.invalid/c"}, nil
		}
		return Track{}, errors.New("blocked")
	})
	if err != nil || track.ID != "c" {
		t.Fatalf("walk = %+v, %v; want hit c", track, err)
	}
	if len(tried) != 3 {
		t.Fatalf("tried %v, want [a b c]", tried)
	}

	// Cap: never try a 5th hit.
	tried = nil
	_, err = walkAlternateHits(hits, func(hit Track) (Track, error) {
		tried = append(tried, hit.ID)
		return Track{}, errors.New("blocked")
	})
	if err == nil {
		t.Fatal("all blocked must error")
	}
	if len(tried) != alternateHitCap {
		t.Fatalf("tried %v, want cap %d", tried, alternateHitCap)
	}

	// Duplicates and empty ids are skipped, not counted.
	tried = nil
	track, err = walkAlternateHits(
		[]Track{{ID: "a"}, {ID: "a"}, {ID: ""}, {ID: "b"}},
		func(hit Track) (Track, error) {
			tried = append(tried, hit.ID)
			if hit.ID == "b" {
				return Track{ID: "b", StreamURL: "https://example.invalid/b"}, nil
			}
			return Track{}, errors.New("blocked")
		})
	if err != nil || track.ID != "b" || len(tried) != 2 {
		t.Fatalf("walk = %+v, %v, tried %v; want b after [a b]", track, err, tried)
	}
}
