package sites

import (
	"fmt"
	"strconv"
)

// Retention is how many versions a site keeps and whether old ones are
// deleted. Prune stays off until the operator closes the rollback window
// (V16): a restored DB backup must still find every version it references.
type Retention struct {
	Keep  int
	Prune bool
}

// DefaultRetention keeps 5 versions and deletes none.
var DefaultRetention = Retention{Keep: 5}

// ParseRetention reads ARTIFACT_HOST_KEEP_VERSIONS and ARTIFACT_HOST_PRUNE.
// Empty values take the defaults.
func ParseRetention(keep, prune string) (Retention, error) {
	r := DefaultRetention
	if keep != "" {
		n, err := strconv.Atoi(keep)
		if err != nil || n < 1 {
			return Retention{}, fmt.Errorf("ARTIFACT_HOST_KEEP_VERSIONS=%q: want an integer of at least 1", keep)
		}
		r.Keep = n
	}
	switch prune {
	case "", "off":
	case "on":
		r.Prune = true
	default:
		return Retention{}, fmt.Errorf("ARTIFACT_HOST_PRUNE=%q: want on or off", prune)
	}
	return r, nil
}
