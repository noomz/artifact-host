package domain

import (
	"strings"
	"unicode"
)

// ItemKind is what a search result is: a project, folder, or artifact node,
// or a file of an artifact's current version.
type ItemKind string

const (
	ItemProject  ItemKind = "project"
	ItemFolder   ItemKind = "folder"
	ItemArtifact ItemKind = "artifact"
	ItemFile     ItemKind = "file"
)

// ParseItemKind reads a search kind filter; "" means every kind.
func ParseItemKind(s string) (ItemKind, error) {
	switch ItemKind(s) {
	case "", ItemProject, ItemFolder, ItemArtifact, ItemFile:
		return ItemKind(s), nil
	default:
		return "", ErrInvalid
	}
}

// Fold maps each rune to the smallest rune that strings.EqualFold treats as
// equal to it, so a substring of Fold(a) equal to Fold(b) is a
// case-insensitive match of b in a.
func Fold(s string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, s)
}
