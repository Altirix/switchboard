package runner

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Limits are the limits of a unit: MemoryMax in bytes and TasksMax. A field of 0 sets no limit of its own.
//
// The runner's config gives the cap of each kind. A spawn may ask for lower limits, never higher ones: the owner sets
// them in the portal, below what Nix allows.
type Limits struct {
	MemoryMax int64 `json:"memoryMax,omitempty"`
	TasksMax  int64 `json:"tasksMax,omitempty"`
}

// units are the suffixes of a size, as systemd reads them: powers of 1024.
var units = map[byte]int64{'K': 1 << 10, 'M': 1 << 20, 'G': 1 << 30, 'T': 1 << 40}

// ParseBytes reads a size as systemd writes it, such as "512M" or "2G", or a number of bytes. "" gives 0.
func ParseBytes(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	n, mult := s, int64(1)
	if m, ok := units[s[len(s)-1]]; ok {
		n, mult = s[:len(s)-1], m
	}
	v, err := strconv.ParseInt(n, 10, 64)
	if err != nil || v <= 0 || v > (1<<62)/mult {
		return 0, fmt.Errorf("size %q: use a whole number of bytes, or one with K, M, G or T", s)
	}
	return v * mult, nil
}

// ParseLimits reads a MemoryMax and a TasksMax as systemd writes them. "" sets no limit.
func ParseLimits(memoryMax, tasksMax string) (Limits, error) {
	mem, err := ParseBytes(memoryMax)
	if err != nil {
		return Limits{}, fmt.Errorf("memoryMax: %w", err)
	}
	var tasks int64
	if tasksMax != "" {
		tasks, err = strconv.ParseInt(tasksMax, 10, 64)
		if err != nil || tasks <= 0 {
			return Limits{}, fmt.Errorf("tasksMax %q: use a whole number above 0", tasksMax)
		}
	}
	return Limits{MemoryMax: mem, TasksMax: tasks}, nil
}

// Allows refuses limits l that are negative, or above the cap c.
func (c Limits) Allows(l Limits) error {
	var errs []error
	if l.MemoryMax < 0 || (c.MemoryMax > 0 && l.MemoryMax > c.MemoryMax) {
		errs = append(errs, fmt.Errorf("memoryMax %d is not between 0 and the cap of %s that Nix sets", l.MemoryMax, c))
	}
	if l.TasksMax < 0 || (c.TasksMax > 0 && l.TasksMax > c.TasksMax) {
		errs = append(errs, fmt.Errorf("tasksMax %d is not between 0 and the cap of %s that Nix sets", l.TasksMax, c))
	}
	return errors.Join(errs...)
}

// Apply gives the limits of a unit: each field of l, or the cap's where l sets none.
func (c Limits) Apply(l Limits) Limits {
	if l.MemoryMax == 0 {
		l.MemoryMax = c.MemoryMax
	}
	if l.TasksMax == 0 {
		l.TasksMax = c.TasksMax
	}
	return l
}

// String writes the limits for a person, such as "memory 2G, 512 tasks".
func (c Limits) String() string {
	var parts []string
	if c.MemoryMax > 0 {
		parts = append(parts, "memory "+FormatBytes(c.MemoryMax))
	}
	if c.TasksMax > 0 {
		parts = append(parts, strconv.FormatInt(c.TasksMax, 10)+" tasks")
	}
	if len(parts) == 0 {
		return "no limit"
	}
	return strings.Join(parts, ", ")
}

// FormatBytes writes a size with the largest suffix that divides it, as ParseBytes reads it.
func FormatBytes(n int64) string {
	for _, u := range []byte{'T', 'G', 'M', 'K'} {
		if m := units[u]; n%m == 0 {
			return strconv.FormatInt(n/m, 10) + string(u)
		}
	}
	return strconv.FormatInt(n, 10)
}

// MemoryText gives MemoryMax as ParseBytes reads it, or "" for no limit.
func (c Limits) MemoryText() string {
	if c.MemoryMax <= 0 {
		return ""
	}
	return FormatBytes(c.MemoryMax)
}

// TasksText gives TasksMax as ParseLimits reads it, or "" for no limit.
func (c Limits) TasksText() string {
	if c.TasksMax <= 0 {
		return ""
	}
	return strconv.FormatInt(c.TasksMax, 10)
}
