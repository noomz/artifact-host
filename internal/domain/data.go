package domain

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// Site data limits (site-data V5, V6, V12).
const (
	MaxDocBytes    = 1 << 20
	MaxDocs        = 10000
	MaxCollections = 64
	ListPageSize   = 200
	FeedPageSize   = 500
	TombstoneTTL   = 30 * 24 * time.Hour
)

var (
	// ErrTooLarge is a doc body over MaxDocBytes (413 too_large).
	ErrTooLarge = errors.New("too large")
	// ErrDataLimit is a write past MaxDocs or MaxCollections on one site.
	ErrDataLimit = errors.New("site data limit")
	// ErrResync is a feed asked for changes older than the oldest kept
	// tombstone (410 resync): the client must reload the list.
	ErrResync = errors.New("resync")
)

// Collection names a set of docs in one site: [a-z0-9_-]{1,64}.
type Collection struct{ s string }

func ParseCollection(s string) (Collection, error) {
	// "export" is reserved: /v1/sites/{id}/data/export is the owner export.
	if s == "export" || !validName(s, 64, func(c byte) bool { return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' }) {
		return Collection{}, ErrInvalid
	}
	return Collection{s}, nil
}

func (c Collection) String() string { return c.s }

// DocID names a doc in a collection: [A-Za-z0-9._-]{1,128}, not "." or "..".
type DocID struct{ s string }

func ParseDocID(s string) (DocID, error) {
	if s == "." || s == ".." || !validName(s, 128, func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
	}) {
		return DocID{}, ErrInvalid
	}
	return DocID{s}, nil
}

// NewDocID is a random id for a doc created without one.
func NewDocID() DocID { return DocID{randomHex()} }

func (d DocID) String() string { return d.s }
func (d DocID) IsZero() bool   { return d.s == "" }

// Rev is a doc's opaque revision, random per write (V4). Clients echo it in
// If-Match, so it is 1 to 64 letters and digits.
type Rev struct{ s string }

func ParseRev(s string) (Rev, error) {
	if !validName(s, 64, func(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' }) {
		return Rev{}, ErrInvalid
	}
	return Rev{s}, nil
}

func NewRev() Rev { return Rev{randomHex()} }

func (r Rev) String() string { return r.s }

// Seq orders a site's writes. Every write takes the site's next seq, so a
// feed read from a seq misses nothing written after it.
type Seq int64

// ParseSeq reads a feed's since: a whole number, 0 for everything kept.
func ParseSeq(s string) (Seq, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, ErrInvalid
	}
	return Seq(n), nil
}

// DocBody is a doc's JSON text, valid and at most MaxDocBytes.
type DocBody struct{ b []byte }

// ParseDocBody checks the size before it parses, so a body past the cap is
// ErrTooLarge without being read as JSON.
func ParseDocBody(b []byte) (DocBody, error) {
	if len(b) > MaxDocBytes {
		return DocBody{}, ErrTooLarge
	}
	if !json.Valid(b) {
		return DocBody{}, ErrInvalid
	}
	return DocBody{b}, nil
}

func (d DocBody) Bytes() []byte { return d.b }

// Expect is a write's precondition (V4): the doc is absent, where a tombstone
// counts as absent, or its stored rev is the given one. The zero Expect
// matches a zero rev, which no stored doc has.
type Expect struct {
	absent bool
	rev    Rev
}

func ExpectAbsent() Expect        { return Expect{absent: true} }
func ExpectRev(r Rev) Expect      { return Expect{rev: r} }
func (e Expect) Rev() (Rev, bool) { return e.rev, !e.absent }

// DataUsage is what a site's data holds now (I.dataowner): live bytes and
// docs, and each collection with a live doc, by name.
type DataUsage struct {
	Bytes       int64
	Docs        int64
	Collections []CollectionUsage
}

type CollectionUsage struct {
	Name  Collection
	Docs  int64
	Bytes int64
}

// Doc is a live doc with its body.
type Doc struct {
	ID        DocID
	Rev       Rev
	Seq       Seq
	Body      DocBody
	UpdatedAt time.Time
}

// DocInfo is a live doc in a list page.
type DocInfo struct {
	ID        DocID
	Rev       Rev
	Bytes     int64
	UpdatedAt time.Time
}

// ListPage is up to ListPageSize docs by id. Next is the cursor of the next
// page, zero on the last.
type ListPage struct {
	Items []DocInfo
	Next  DocID
}

// Change is one write in a feed: the doc's latest rev and seq, or its
// tombstone.
type Change struct {
	ID      DocID
	Rev     Rev
	Deleted bool
	Seq     Seq
}

// FeedPage is up to FeedPageSize changes oldest first. Seq is where the
// client polls from next.
type FeedPage struct {
	Changes []Change
	Seq     Seq
}

// Written is a write's result. Created is true when no live doc was there.
type Written struct {
	ID      DocID
	Rev     Rev
	Seq     Seq
	Created bool
}

// ConflictError refuses a write whose precondition failed against a live doc
// (409 conflict). Current is that doc.
type ConflictError struct {
	Current Doc
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("conflict: doc %s is at rev %s", e.Current.ID, e.Current.Rev)
}

func validName(s string, max int, ok func(byte) bool) bool {
	if len(s) == 0 || len(s) > max {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !ok(s[i]) {
			return false
		}
	}
	return true
}

func randomHex() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
