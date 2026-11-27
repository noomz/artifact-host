package domain

import "testing"

func TestThumbnailsOnNearestExplicitWins(t *testing.T) {
	node := func(th Thumbnails) Node { return Node{Thumbnails: th} }
	tests := []struct {
		name  string
		chain []Node
		want  bool
	}{
		{"default on", []Node{node(ThumbsInherit), node(ThumbsInherit)}, true},
		{"own off", []Node{node(ThumbsOff), node(ThumbsOn)}, false},
		{"own on beats ancestor off", []Node{node(ThumbsOn), node(ThumbsOff)}, true},
		{"nearest ancestor off", []Node{node(ThumbsInherit), node(ThumbsOff), node(ThumbsOn)}, false},
		{"nearest ancestor on", []Node{node(ThumbsInherit), node(ThumbsOn), node(ThumbsOff)}, true},
		{"project off", []Node{node(ThumbsInherit), node(ThumbsInherit), node(ThumbsOff)}, false},
	}
	for _, tc := range tests {
		if got := ThumbnailsOn(tc.chain); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestParseThumbnails(t *testing.T) {
	for _, s := range []string{"on", "off", "inherit"} {
		if got, err := ParseThumbnails(s); err != nil || string(got) != s {
			t.Errorf("%q: %q %v", s, got, err)
		}
	}
	for _, s := range []string{"", "ON", "yes", "maybe"} {
		if _, err := ParseThumbnails(s); err != ErrInvalid {
			t.Errorf("%q: err %v, want ErrInvalid", s, err)
		}
	}
	if _, err := ParseThumbnailsHeader("inherit"); err != ErrInvalid {
		t.Errorf("publish header takes on or off only, inherit gave %v", err)
	}
}

func TestThumbMoves(t *testing.T) {
	legal := map[[2]ThumbState]bool{
		{ThumbPending, ThumbRendering}: true,
		{ThumbRendering, ThumbDone}:    true,
		{ThumbRendering, ThumbFailed}:  true,
		{ThumbRendering, ThumbSkipped}: true,
		{ThumbRendering, ThumbPending}: true,
		{ThumbSkipped, ThumbPending}:   true,
	}
	all := []ThumbState{ThumbPending, ThumbRendering, ThumbDone, ThumbFailed, ThumbSkipped}
	for _, from := range all {
		for _, to := range all {
			if got := CanMoveThumb(from, to); got != legal[[2]ThumbState{from, to}] {
				t.Errorf("%s -> %s: %v", from, to, got)
			}
		}
	}
}
