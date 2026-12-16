package units

import (
	"fmt"
	"strconv"
	"strings"
)

// Range is a span of addresses, from Lo up to but not with Hi (docs/design.md, section 9.2).
type Range struct{ Lo, Hi uint64 }

// ParseAddr reads an address: hex with 0x, or decimal.
func ParseAddr(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	base := 10
	if h, ok := strings.CutPrefix(strings.ToLower(s), "0x"); ok {
		s, base = h, 16
	}
	a, err := strconv.ParseUint(s, base, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not an address: use hex with 0x, or decimal", s)
	}
	return a, nil
}

// ParseRange reads "lo-hi", such as "0x08004000-0x08008000". hi is not in the range, and must be more than lo.
func ParseRange(s string) (Range, error) {
	lo, hi, ok := strings.Cut(s, "-")
	if !ok {
		return Range{}, fmt.Errorf("range %q: use lo-hi, such as 0x1000-0x2000", s)
	}
	var r Range
	var err error
	if r.Lo, err = ParseAddr(lo); err != nil {
		return Range{}, fmt.Errorf("range %q: %w", s, err)
	}
	if r.Hi, err = ParseAddr(hi); err != nil {
		return Range{}, fmt.Errorf("range %q: %w", s, err)
	}
	if r.Hi <= r.Lo {
		return Range{}, fmt.Errorf("range %q: the end must be more than the start", s)
	}
	return r, nil
}

// Has reports whether the range holds an address.
func (r Range) Has(a uint64) bool { return a >= r.Lo && a < r.Hi }

// RangeOwner gives the unit whose range holds an address. When more than one does, the smallest range wins, so a
// function set inside a region owns its functions. A range that does not parse holds nothing: Plan.Check refuses it.
func RangeOwner(list []Unit, a uint64) (Unit, bool) {
	best, size, found := Unit{}, uint64(0), false
	for _, u := range list {
		for _, s := range u.Ranges {
			r, err := ParseRange(s)
			if err == nil && r.Has(a) && (!found || r.Hi-r.Lo < size) {
				best, size, found = u, r.Hi-r.Lo, true
			}
		}
	}
	return best, found
}
