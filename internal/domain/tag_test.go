package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizeTag(t *testing.T) {
	thai50 := strings.Repeat("ก", MaxTagRunes)
	for _, tc := range []struct{ in, want string }{
		{"Draft", "draft"},
		{"  MiXeD Case  ", "mixed case"},
		{"รายงาน", "รายงาน"},
		{"ÉTÉ", "été"},
		{"q3:review", "q3:review"},
		{thai50, thai50},
		{"\tTabbed\n", "tabbed"},
	} {
		got, err := NormalizeTag(tc.in)
		if err != nil || got != Tag(tc.want) {
			t.Errorf("NormalizeTag(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	nel := "a" + string(rune(0x85)) + "b"
	for _, in := range []string{"", "   ", "a/b", "/", "a\tb", "a\x00b", nel, thai50 + "ก", strings.Repeat("a", MaxTagRunes+1), "\xff"} {
		if got, err := NormalizeTag(in); !errors.Is(err, ErrInvalid) {
			t.Errorf("NormalizeTag(%q) = %q, %v; want ErrInvalid", in, got, err)
		}
	}
}
