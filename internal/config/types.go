package config

import (
	"fmt"
	"math"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Bytes is a size written like 16GiB, 500MB or 1.5TiB.
type Bytes int64

const (
	KiB Bytes = 1 << 10
	MiB Bytes = 1 << 20
	GiB Bytes = 1 << 30
	TiB Bytes = 1 << 40
)

var units = []struct {
	suffix string
	size   float64
}{
	{"tib", 1 << 40}, {"gib", 1 << 30}, {"mib", 1 << 20}, {"kib", 1 << 10},
	{"tb", 1e12}, {"gb", 1e9}, {"mb", 1e6}, {"kb", 1e3}, {"b", 1},
}

// ParseBytes reads a size. A bare number is refused: 16 could mean anything.
func ParseBytes(s string) (Bytes, error) {
	in := strings.ToLower(strings.TrimSpace(s))
	for _, u := range units {
		num, ok := strings.CutSuffix(in, u.suffix)
		if !ok {
			continue
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
		if err != nil || f < 0 || math.IsNaN(f) || f*u.size > math.MaxInt64/2 {
			return 0, fmt.Errorf("%q is not a size", s)
		}
		return Bytes(f * u.size), nil
	}
	return 0, fmt.Errorf("%q needs a unit, such as 16GiB or 500MB", s)
}

// String is for people and rounds to one decimal.
func (b Bytes) String() string {
	for _, u := range units[:4] {
		if float64(b) >= u.size {
			return trimZero(float64(b)/u.size) + strings.ToUpper(u.suffix[:1]) + "iB"
		}
	}
	return strconv.FormatInt(int64(b), 10) + "B"
}

// Network is a network such as 10.0.8.0/24, or a single address.
type Network struct{ netip.Prefix }

// ParseNetwork reads 10.0.8.0/24 or 10.0.8.1.
func ParseNetwork(s string) (Network, error) {
	p, err := netip.ParsePrefix(s)
	if a, wrong := netip.ParseAddr(s); wrong == nil {
		p, err = a.WithZone("").Prefix(a.BitLen())
	}
	if err != nil {
		return Network{}, fmt.Errorf("%q is not an address or network", s)
	}
	return Network{p.Masked()}, nil
}

func (n Network) String() string {
	if n.IsSingleIP() {
		return n.Addr().String()
	}
	return n.Prefix.String()
}

func (n *Network) UnmarshalYAML(node *yaml.Node) error {
	v, err := ParseNetwork(node.Value)
	if err != nil {
		return at(node, err)
	}
	*n = v
	return nil
}

func (n Network) MarshalYAML() (any, error) { return n.String(), nil }

func trimZero(f float64) string {
	return strings.TrimSuffix(strconv.FormatFloat(f, 'f', 1, 64), ".0")
}

// MiB is b in mebibytes, rounded down.
func (b Bytes) MiB() int64 { return int64(b / MiB) }

// GiB is b in gibibytes, rounded up so that a request is never cut short.
func (b Bytes) GiB() int64 { return int64((b + GiB - 1) / GiB) }

func (b *Bytes) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseBytes(n.Value)
	if err != nil {
		return at(n, err)
	}
	*b = v
	return nil
}

// MarshalYAML keeps the exact value.
func (b Bytes) MarshalYAML() (any, error) {
	for _, u := range units[:4] {
		if b != 0 && b%Bytes(u.size) == 0 {
			return strconv.FormatInt(int64(b/Bytes(u.size)), 10) + strings.ToUpper(u.suffix[:1]) + "iB", nil
		}
	}
	return strconv.FormatInt(int64(b), 10) + "B", nil
}

// Duration is a time span written like 90s, 6h or 14d.
type Duration time.Duration

// Day is not in package time because a day is not always 24 hours. Here it is.
const Day = 24 * time.Hour

// ParseDuration reads what time.ParseDuration reads, plus d for days.
func ParseDuration(s string) (Duration, error) {
	in := strings.TrimSpace(s)
	var total time.Duration
	if days, rest, ok := strings.Cut(in, "d"); ok {
		n, err := strconv.ParseFloat(days, 64)
		if err != nil || n < 0 || n > 36500 {
			return 0, fmt.Errorf("%q is not a duration", s)
		}
		total = time.Duration(n * float64(Day))
		if in = rest; in == "" {
			return Duration(total), nil
		}
	}
	d, err := time.ParseDuration(in)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%q is not a duration, write something like 90s, 6h or 14d", s)
	}
	return Duration(total + d), nil
}

func (d Duration) String() string {
	t := time.Duration(d)
	if t >= Day && t%Day == 0 {
		return strconv.FormatInt(int64(t/Day), 10) + "d"
	}
	s := t.String()
	s = strings.TrimSuffix(s, "m0s")
	if s != t.String() {
		s += "m"
		s = strings.TrimSuffix(s, "h0m")
		if !strings.HasSuffix(s, "m") {
			s += "h"
		}
	}
	return s
}

// D is d as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseDuration(n.Value)
	if err != nil {
		return at(n, err)
	}
	*d = v
	return nil
}

func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

// Hours is a weekly schedule in local time, written like "mon-fri 19:00-08:00".
// Several windows are separated by commas. A window that ends before it starts
// runs into the next day. Empty means always.
type Hours struct {
	windows []window
	text    string
}

type window struct {
	days       [7]bool // by the day the window starts on
	start, end int     // minutes since midnight; end may exceed a day
}

const minutesPerDay = 24 * 60

var dayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// ParseHours reads a schedule.
func ParseHours(s string) (Hours, error) {
	h := Hours{text: strings.TrimSpace(s)}
	if h.text == "" {
		return h, nil
	}
	for part := range strings.SplitSeq(h.text, ",") {
		w, err := parseWindow(strings.ToLower(strings.TrimSpace(part)))
		if err != nil {
			return Hours{}, fmt.Errorf("%q: %w, write something like \"mon-fri 19:00-08:00\"", s, err)
		}
		h.windows = append(h.windows, w)
	}
	return h, nil
}

func parseWindow(s string) (window, error) {
	var w window
	fields := strings.Fields(s)
	var span string
	switch len(fields) {
	case 1:
		for i := range w.days {
			w.days[i] = true
		}
		span = fields[0]
	case 2:
		from, to, isRange := strings.Cut(fields[0], "-")
		a, err := dayIndex(from)
		if err != nil {
			return w, err
		}
		b := a
		if isRange {
			if b, err = dayIndex(to); err != nil {
				return w, err
			}
		}
		for i := a; ; i = (i + 1) % 7 {
			w.days[i] = true
			if i == b {
				break
			}
		}
		span = fields[1]
	default:
		return w, fmt.Errorf("cannot read window")
	}
	from, to, ok := strings.Cut(span, "-")
	if !ok {
		return w, fmt.Errorf("missing end time")
	}
	var err error
	if w.start, err = clock(from); err != nil {
		return w, err
	}
	if w.end, err = clock(to); err != nil {
		return w, err
	}
	if w.end <= w.start {
		w.end += minutesPerDay
	}
	return w, nil
}

func dayIndex(s string) (int, error) {
	for i, n := range dayNames {
		if s == n {
			return i, nil
		}
	}
	return 0, fmt.Errorf("unknown day %q", s)
}

func clock(s string) (int, error) {
	hh, mm, ok := strings.Cut(s, ":")
	h, err1 := strconv.Atoi(hh)
	m, err2 := strconv.Atoi(mm)
	if !ok || err1 != nil || err2 != nil || len(mm) != 2 || h < 0 || h > 24 || m < 0 || m > 59 || h*60+m > minutesPerDay {
		return 0, fmt.Errorf("%q is not a time", s)
	}
	return h*60 + m, nil
}

// Always reports whether no schedule was given.
func (h Hours) Always() bool { return len(h.windows) == 0 }

// Contains reports whether t falls into the schedule.
func (h Hours) Contains(t time.Time) bool {
	if h.Always() {
		return true
	}
	now, today := t.Hour()*60+t.Minute(), int(t.Weekday())
	yesterday := (today + 6) % 7
	for _, w := range h.windows {
		if w.days[today] && now >= w.start && now < w.end {
			return true
		}
		if w.days[yesterday] && now+minutesPerDay < w.end {
			return true
		}
	}
	return false
}

func (h Hours) String() string { return h.text }

// IsZero lets YAML leave out an empty schedule.
func (h Hours) IsZero() bool { return h.Always() }

func (h *Hours) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseHours(n.Value)
	if err != nil {
		return at(n, err)
	}
	*h = v
	return nil
}

func (h Hours) MarshalYAML() (any, error) { return h.text, nil }

func at(n *yaml.Node, err error) error { return fmt.Errorf("line %d: %w", n.Line, err) }
