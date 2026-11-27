package domain

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Tag is a normalized tag (V9). Build it with NormalizeTag.
type Tag string

// MaxTagRunes is the longest tag, in Unicode characters.
const MaxTagRunes = 50

// MaxTags is the most tags one node or one file may carry.
const MaxTags = 20

// NormalizeTag trims and lowercases s and returns it as a Tag, or ErrInvalid
// when the result is empty, longer than MaxTagRunes, or holds a "/" or a
// control character.
func NormalizeTag(s string) (Tag, error) {
	if !utf8.ValidString(s) {
		return "", ErrInvalid
	}
	s = strings.ToLower(strings.TrimSpace(s))
	if n := utf8.RuneCountInString(s); n == 0 || n > MaxTagRunes {
		return "", ErrInvalid
	}
	for _, r := range s {
		if r == '/' || unicode.IsControl(r) {
			return "", ErrInvalid
		}
	}
	return Tag(s), nil
}
