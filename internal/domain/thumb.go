package domain

import "errors"

// ErrUnavailable means a service the request needs, such as the renderer, did
// not answer. The work may succeed later.
var ErrUnavailable = errors.New("unavailable")

// ThumbState is where the thumbnail job of one version is (V20). The legal
// moves are listed once, in thumbMoves.
type ThumbState string

const (
	// ThumbPending: waiting for the worker.
	ThumbPending ThumbState = "pending"
	// ThumbRendering: the worker holds it; the renderer is drawing the page.
	ThumbRendering ThumbState = "rendering"
	// ThumbDone: the PNG is stored at {site}/_thumb/{version}.png.
	ThumbDone ThumbState = "done"
	// ThumbFailed: the page could not be drawn; not retried.
	ThumbFailed ThumbState = "failed"
	// ThumbSkipped: not drawn, or the drawing was discarded, because the
	// setting is off or the version stopped being current, committed, or
	// live. Turning the setting on again requeues it.
	ThumbSkipped ThumbState = "skipped"
)

var thumbMoves = map[ThumbState][]ThumbState{
	ThumbPending: {ThumbRendering},
	// Back to pending when the renderer is down or the job was cancelled
	// while its version stays current.
	ThumbRendering: {ThumbDone, ThumbFailed, ThumbSkipped, ThumbPending},
	ThumbSkipped:   {ThumbPending},
}

// CanMoveThumb reports whether a thumbnail job may go from one state to
// another.
func CanMoveThumb(from, to ThumbState) bool {
	for _, s := range thumbMoves[from] {
		if s == to {
			return true
		}
	}
	return false
}

// ParseThumbnails reads a node's thumbnail setting from a PATCH body, which
// may also set inherit.
func ParseThumbnails(s string) (Thumbnails, error) {
	switch Thumbnails(s) {
	case ThumbsOn, ThumbsOff, ThumbsInherit:
		return Thumbnails(s), nil
	default:
		return "", ErrInvalid
	}
}

// ThumbnailsOn is the effective thumbnail setting of chain[0] (V18): the
// nearest explicit on or off on the node or its ancestors, else on.
func ThumbnailsOn(chain []Node) bool {
	for _, n := range chain {
		switch n.Thumbnails {
		case ThumbsOn:
			return true
		case ThumbsOff:
			return false
		}
	}
	return true
}
