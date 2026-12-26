package spelling

import (
	"slices"
	"testing"
)

func TestClosest(t *testing.T) {
	for _, tc := range []struct {
		word       string
		candidates []string
		want       string
	}{
		{"sunsett", []string{"sunsets", "sunset"}, "sunsets"}, // both one edit: the first
		{"sunsett", []string{"sunrise", "sunset"}, "sunset"},
		{"photografy", []string{"photographer", "photography"}, "photography"},
		{"restoratoin", []string{"restorations", "restoration"}, "restoration"}, // a swap is one edit
		{"huose", []string{"hose", "house"}, "hose"},
		{"huose", []string{"horse", "house"}, "house"}, // five letters, so only as one edit
		{"lanch", []string{"lynx", "launch"}, "launch"},
		{"lanch", []string{"lunge"}, ""}, // five letters: one edit only
		{"kitchn", []string{"chicken"}, ""},
		{"éclar", []string{"éclair"}, "éclair"}, // letters, not bytes
		{"sunsett", nil, ""},
	} {
		if got := closest(tc.word, tc.candidates); got != tc.want {
			t.Errorf("closest(%q, %q) = %q, want %q", tc.word, tc.candidates, got, tc.want)
		}
	}
}

func TestSwaps(t *testing.T) {
	if got := swaps("añb"); !slices.Equal(got, []string{"ñab", "abñ"}) {
		t.Fatalf("swaps = %q", got)
	}
}

func TestCorrectable(t *testing.T) {
	for word, want := range map[string]bool{"suns": true, "sun": false, "日本語": false, "éclair": true, "r2d2": false, "c++x": false} {
		if got := correctable(word); got != want {
			t.Errorf("correctable(%q) = %t, want %t", word, got, want)
		}
	}
}
