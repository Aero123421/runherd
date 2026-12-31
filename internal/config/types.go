package config

import (
	"errors"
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
	size   int64
}{
	{"tib", 1 << 40}, {"gib", 1 << 30}, {"mib", 1 << 20}, {"kib", 1 << 10},
	{"tb", 1e12}, {"gb", 1e9}, {"mb", 1e6}, {"kb", 1e3}, {"b", 1},
}

// parseDecimalScaled parses an unsigned decimal number multiplied by scale as
// an exact integer in [0, maxVal]. Signs, exponents, hex, underscores, NaN/Inf,
// overflow, and fractional remainders are rejected.
func parseDecimalScaled(raw string, scale, maxVal int64) (int64, error) {
	if raw == "" || scale <= 0 || maxVal < 0 {
		return 0, errors.New("invalid number")
	}
	intPart, fracPart, hasDot := strings.Cut(raw, ".")
	if intPart == "" && (!hasDot || fracPart == "") {
		return 0, errors.New("invalid number")
	}
	if hasDot && fracPart == "" {
		return 0, errors.New("invalid number")
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return 0, errors.New("invalid number")
		}
	}
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] < '0' || fracPart[i] > '9' {
			return 0, errors.New("invalid number")
		}
	}
	intPart = strings.TrimLeft(intPart, "0")
	fracPart = strings.TrimRight(fracPart, "0")

	var whole int64
	if intPart != "" {
		n, err := strconv.ParseInt(intPart, 10, 64)
		if err != nil {
			return 0, errors.New("overflow")
		}
		if n > maxVal/scale {
			return 0, errors.New("overflow")
		}
		whole = n * scale
	}

	var frac int64
	if fracPart != "" {
		// Compute (fracVal * scale) / 10^len(fracPart) exactly using uint64/int64 steps.
		// Reduce scale and denom by factors of 2 and 5 first to avoid needless overflow.
		rem := scale
		twos, fives := 0, 0
		for twos < len(fracPart) && rem%2 == 0 {
			rem /= 2
			twos++
		}
		for fives < len(fracPart) && rem%5 == 0 {
			rem /= 5
			fives++
		}
		// Compute exact divisor = 10^len(fracPart) / (2^twos * 5^fives).
		need2 := len(fracPart) - twos
		need5 := len(fracPart) - fives
		div := int64(1)
		for range need2 {
			if div > math.MaxInt64/2 {
				return 0, errors.New("fractional value")
			}
			div *= 2
		}
		for range need5 {
			if div > math.MaxInt64/5 {
				return 0, errors.New("fractional value")
			}
			div *= 5
		}
		fracVal, err := strconv.ParseInt(fracPart, 10, 64)
		if err != nil || fracVal%div != 0 {
			return 0, errors.New("fractional value")
		}
		q := fracVal / div
		if q > (maxVal-whole)/rem {
			return 0, errors.New("overflow")
		}
		frac = q * rem
	}
	return whole + frac, nil
}

// ParseBytes reads a size. A bare number is refused: 16 could mean anything.
func ParseBytes(s string) (Bytes, error) {
	in := strings.ToLower(strings.TrimSpace(s))
	for _, u := range units {
		num, ok := strings.CutSuffix(in, u.suffix)
		if !ok {
			continue
		}
		n, err := parseDecimalScaled(strings.TrimSpace(num), u.size, math.MaxInt64/2)
		if err != nil {
			return 0, fmt.Errorf("%q is not a size", s)
		}
		return Bytes(n), nil
	}
	return 0, fmt.Errorf("%q needs a unit, such as 16GiB or 500MB", s)
}

// String is for people and rounds to one decimal.
func (b Bytes) String() string {
	for _, u := range units[:4] {
		if b >= Bytes(u.size) {
			return trimZero(float64(b)/float64(u.size)) + strings.ToUpper(u.suffix[:1]) + "iB"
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
		if a.Zone() != "" {
			return Network{}, fmt.Errorf("%q is not an address or network", s)
		}
		p, err = a.Prefix(a.BitLen())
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
	s, err := scalarString(node, "network")
	if err != nil {
		return err
	}
	v, err := ParseNetwork(s)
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
	s, err := scalarString(n, "size")
	if err != nil {
		return err
	}
	v, err := ParseBytes(s)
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

// maxDuration bounds configured durations so adding or subtracting an hour
// margin around them can never overflow time.Duration.
const maxDuration = Duration(36500 * Day)

// ParseDuration reads what time.ParseDuration reads, plus d for days.
func ParseDuration(s string) (Duration, error) {
	in := strings.TrimSpace(s)
	if in == "" || strings.HasPrefix(in, "+") || strings.HasPrefix(in, "-") {
		return 0, fmt.Errorf("%q is not a duration, write something like 90s, 6h or 14d", s)
	}
	var total time.Duration
	if days, rest, ok := strings.Cut(in, "d"); ok {
		n, err := parseDecimalScaled(days, int64(Day), int64(maxDuration))
		if err != nil {
			return 0, fmt.Errorf("%q is not a duration", s)
		}
		total = time.Duration(n)
		if in = rest; in == "" {
			return Duration(total), nil
		}
		if strings.HasPrefix(in, "+") || strings.HasPrefix(in, "-") {
			return 0, fmt.Errorf("%q is not a duration, write something like 90s, 6h or 14d", s)
		}
	}
	d, err := time.ParseDuration(in)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%q is not a duration, write something like 90s, 6h or 14d", s)
	}
	if d > time.Duration(math.MaxInt64)-total {
		return 0, fmt.Errorf("%q is too large for a duration", s)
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
	s, err := scalarString(n, "duration")
	if err != nil {
		return err
	}
	v, err := ParseDuration(s)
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
	if !ok || len(hh) < 1 || len(hh) > 2 || len(mm) != 2 || !allDigits(hh) || !allDigits(mm) {
		return 0, fmt.Errorf("%q is not a time", s)
	}
	h, err1 := strconv.Atoi(hh)
	m, err2 := strconv.Atoi(mm)
	if err1 != nil || err2 != nil || h < 0 || h > 24 || m < 0 || m > 59 || h*60+m > minutesPerDay {
		return 0, fmt.Errorf("%q is not a time", s)
	}
	return h*60 + m, nil
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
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
	s, err := scalarString(n, "schedule")
	if err != nil {
		return err
	}
	v, err := ParseHours(s)
	if err != nil {
		return at(n, err)
	}
	*h = v
	return nil
}

func (h Hours) MarshalYAML() (any, error) { return h.text, nil }

func scalarString(n *yaml.Node, what string) (string, error) {
	if n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
		return "", at(n, fmt.Errorf("must be a %s string", what))
	}
	return n.Value, nil
}

func at(n *yaml.Node, err error) error { return fmt.Errorf("line %d: %w", n.Line, err) }
