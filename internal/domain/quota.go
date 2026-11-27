package domain

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Quota is an owner's stored bytes against its limit (V14). Usage is nil
// while any of the owner's versions lacks its inventory (V15). Limit is nil
// when the owner has none. Enforced is false while any version anywhere
// lacks its inventory, or when there is no limit.
type Quota struct {
	Owner    ProjectOwner
	Name     string
	Usage    *int64
	Limit    *int64
	Enforced bool
}

// QuotaError refuses a publish whose bytes would take its owner's usage past
// the limit.
type QuotaError struct {
	Usage int64
	Limit int64
}

func (e *QuotaError) Error() string {
	return fmt.Sprintf("quota exceeded: %d of %d bytes used", e.Usage, e.Limit)
}

var byteUnits = []struct {
	suffix string
	shift  uint
}{{"TiB", 40}, {"GiB", 30}, {"MiB", 20}, {"KiB", 10}, {"B", 0}}

// ParseByteSize reads a size as plain bytes or as a whole number with a
// KiB, MiB, GiB, or TiB suffix.
func ParseByteSize(s string) (int64, error) {
	num, shift := strings.TrimSpace(s), uint(0)
	for _, u := range byteUnits {
		if n, ok := strings.CutSuffix(num, u.suffix); ok {
			num, shift = strings.TrimSpace(n), u.shift
			break
		}
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt64>>shift {
		return 0, fmt.Errorf("%q: %w: want bytes, or a whole number of KiB, MiB, GiB, or TiB", s, ErrInvalid)
	}
	return n << shift, nil
}
