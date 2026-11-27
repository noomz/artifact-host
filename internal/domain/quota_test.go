package domain

import (
	"errors"
	"testing"
)

func TestParseByteSize(t *testing.T) {
	for in, want := range map[string]int64{
		"0":          0,
		"1048576":    1 << 20,
		"500MiB":     500 << 20,
		"1GiB":       1 << 30,
		" 2 KiB ":    2 << 10,
		"3TiB":       3 << 40,
		"7B":         7,
		"8388607TiB": 8388607 << 40,
	} {
		got, err := ParseByteSize(in)
		if err != nil || got != want {
			t.Errorf("ParseByteSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "-1", "1.5GiB", "1GB", "1gib", "MiB", "8388608TiB", "9223372036854775808"} {
		if _, err := ParseByteSize(in); !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseByteSize(%q) error = %v; want ErrInvalid", in, err)
		}
	}
}
