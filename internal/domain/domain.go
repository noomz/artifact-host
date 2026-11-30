package domain

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

type UserID string
type TeamID string
type SiteID string
type VersionID string

type Visibility string

const (
	VisPublic Visibility = "public"
	VisOwner  Visibility = "owner"
	VisTeam   Visibility = "team"
	// VisInherit is a project or folder that adds no restriction of its own.
	VisInherit Visibility = "inherit"
)

type Site struct {
	Name       string
	ID         SiteID
	Owner      UserID
	Team       TeamID
	Visibility Visibility
	Current    VersionID
	// Data is the owner's switch for shared site data. Whether a request may
	// use it is still decided by Access and EffectivePublic.
	Data bool
}

type User struct {
	ID   UserID
	Name string
}

type Team struct {
	ID   TeamID
	Name string
}

type Principal struct {
	User  UserID
	Teams []TeamID
	Admin bool
}

type File struct {
	Path        string
	Body        []byte
	ContentType string
}

type PasswordID string
type LinkID string

// SitePassword is a site's password grant. Hash is an argon2id string.
type SitePassword struct {
	ID   PasswordID
	Site SiteID
	Hash string
}

// SiteLink is a share link grant. Its token is stored only as a hash, which
// this type leaves out so it is safe to list.
type SiteLink struct {
	ID        LinkID
	Site      SiteID
	Label     string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// GrantSession is a viewer session from exactly one grant: Password or Link.
type GrantSession struct {
	Site      SiteID
	Password  PasswordID
	Link      LinkID
	ExpiresAt time.Time
}

var (
	ErrUnauthorized = errors.New("unauthorized")
	ErrForbidden    = errors.New("forbidden")
	ErrNotFound     = errors.New("not found")
	ErrInvalid      = errors.New("invalid")
)

func NormalizeName(name string) (string, error) {
	if !utf8.ValidString(name) {
		return "", ErrInvalid
	}
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > 200 {
		return "", ErrInvalid
	}
	return name, nil
}

func ParseVisibility(s string) (Visibility, error) {
	switch Visibility(s) {
	case VisPublic, VisOwner, VisTeam:
		return Visibility(s), nil
	default:
		return "", ErrInvalid
	}
}

func (v Visibility) Check(team TeamID) error {
	if v == VisTeam && team == "" {
		return ErrInvalid
	}
	if v != VisTeam && team != "" {
		return ErrInvalid
	}
	return nil
}

func InTeam(teams []TeamID, id TeamID) bool {
	for _, t := range teams {
		if t == id {
			return true
		}
	}
	return false
}
