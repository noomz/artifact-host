package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestDocBodyCap(t *testing.T) {
	exact := []byte(`"` + strings.Repeat("x", MaxDocBytes-2) + `"`)
	if _, err := ParseDocBody(exact); err != nil {
		t.Fatalf("exactly 1 MiB: %v", err)
	}
	over := append(append([]byte{}, exact...), ' ')
	if _, err := ParseDocBody(over); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("1 MiB + 1: %v, want ErrTooLarge", err)
	}
	// Past the cap, the size refuses it before any parse.
	if _, err := ParseDocBody(make([]byte, MaxDocBytes+1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("invalid JSON past the cap: %v, want ErrTooLarge", err)
	}
	for _, bad := range []string{"", "{", "{} {}", "nul"} {
		if _, err := ParseDocBody([]byte(bad)); !errors.Is(err, ErrInvalid) {
			t.Errorf("body %q: %v, want ErrInvalid", bad, err)
		}
	}
}

func TestDataNames(t *testing.T) {
	ok := func(err error) bool { return err == nil }
	parse := map[string]func(string) error{
		"collection": func(s string) error { _, err := ParseCollection(s); return err },
		"id":         func(s string) error { _, err := ParseDocID(s); return err },
		"rev":        func(s string) error { _, err := ParseRev(s); return err },
		"seq":        func(s string) error { _, err := ParseSeq(s); return err },
	}
	cases := []struct {
		kind, in string
		valid    bool
	}{
		{"collection", strings.Repeat("c", 64), true},
		{"collection", strings.Repeat("c", 65), false},
		{"collection", "my_notes-2", true},
		{"collection", "Notes", false},
		{"collection", "no.tes", false},
		{"collection", "", false},
		{"collection", "export", false},
		{"collection", "exports", true},
		{"id", strings.Repeat("i", 128), true},
		{"id", strings.Repeat("i", 129), false},
		{"id", "A-z.0_9", true},
		{"id", ".", false},
		{"id", "..", false},
		{"id", "...", true},
		{"id", "a/b", false},
		{"id", "", false},
		{"rev", NewRev().String(), true},
		{"rev", `"r"`, false},
		{"rev", "", false},
		{"seq", "0", true},
		{"seq", "42", true},
		{"seq", "-1", false},
		{"seq", "x", false},
	}
	for _, c := range cases {
		if got := ok(parse[c.kind](c.in)); got != c.valid {
			t.Errorf("%s %q valid = %v, want %v", c.kind, c.in, got, c.valid)
		}
	}
	if _, err := ParseDocID(NewDocID().String()); err != nil {
		t.Fatalf("server doc id does not parse: %v", err)
	}
}
