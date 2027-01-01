package config

import (
	"fmt"
	"math/bits"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	// RateScale is the fixed-point scale for per-minute rates (micro-units).
	RateScale int64 = 1_000_000
	// MaxRateMicros bounds a configured per-minute rate to 10,000 currency/min.
	MaxRateMicros int64 = 10_000 * RateScale
)

// Rate is an exact fixed-point per-minute rate in micro-units of currency
// (1_000_000 = 1.000000 per minute). No float64 parsing is used.
type Rate int64

// ParseRate parses an unsigned decimal string with up to 6 fractional digits
// into micro-units of currency per minute.
func ParseRate(raw string) (Rate, error) {
	v, err := parseDecimalScaled(raw, RateScale, MaxRateMicros)
	if err != nil {
		return 0, fmt.Errorf("%q is not a valid rate (expected unsigned decimal up to 10000 with at most 6 decimals)", raw)
	}
	return Rate(v), nil
}

// FormatDecimal formats micro-units with up to 6 decimals, stripping trailing zeros.
func (r Rate) String() string {
	return formatMicrosTrimmed(int64(r))
}

func formatMicrosTrimmed(micros int64) string {
	if micros == 0 {
		return "0"
	}
	neg := micros < 0
	var mag uint64
	if neg {
		mag = uint64(-(micros + 1)) + 1
	} else {
		mag = uint64(micros)
	}
	whole := mag / uint64(RateScale)
	frac := mag % uint64(RateScale)
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	b.WriteString(strconv.FormatUint(whole, 10))
	if frac > 0 {
		fs := fmt.Sprintf("%06d", frac)
		fs = strings.TrimRight(fs, "0")
		b.WriteByte('.')
		b.WriteString(fs)
	}
	return b.String()
}

// UnmarshalYAML accepts plain YAML strings or numbers and parses Node.Value
// directly without going through float64.
func (r *Rate) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return at(n, fmt.Errorf("must be a rate string or number"))
	}
	switch n.Tag {
	case "!!str", "!!int", "!!float":
	default:
		return at(n, fmt.Errorf("must be a rate string or number"))
	}
	v, err := ParseRate(n.Value)
	if err != nil {
		return at(n, err)
	}
	*r = v
	return nil
}

// MarshalYAML emits the exact decimal representation as a string.
func (r Rate) MarshalYAML() (any, error) {
	return r.String(), nil
}

// Pricing configures optional hosted-runner reference rates per VM size.
// Runherd ships no built-in vendor rates and no default currency.
type Pricing struct {
	Currency    string          `yaml:"currency,omitempty"`
	RoundTo     Duration        `yaml:"round_to,omitempty"`
	MinDuration *Duration       `yaml:"min_duration,omitempty"`
	Exclude     []string        `yaml:"exclude,omitempty"`
	Rates       map[string]Rate `yaml:"rates,omitempty"`
}

// Enabled reports whether reference pricing has any configured rates.
func (p Pricing) Enabled() bool {
	return len(p.Rates) > 0
}

// EffectiveRoundTo returns the configured per-job ceiling unit, defaulting to 1m.
func (p Pricing) EffectiveRoundTo() time.Duration {
	if p.RoundTo == 0 {
		return time.Minute
	}
	return p.RoundTo.D()
}

// EffectiveMinDuration returns the configured minimum billed duration per
// started job, defaulting to EffectiveRoundTo().
func (p Pricing) EffectiveMinDuration() time.Duration {
	if p.MinDuration == nil {
		return p.EffectiveRoundTo()
	}
	return p.MinDuration.D()
}

// ExcludesRepo reports whether repo matches an entry in Exclude
// (case-insensitive owner or owner/repo).
func (p Pricing) ExcludesRepo(repo string) bool {
	if len(p.Exclude) == 0 || repo == "" {
		return false
	}
	account, _, _ := strings.Cut(repo, "/")
	return slices.ContainsFunc(p.Exclude, func(ex string) bool {
		return strings.EqualFold(ex, repo) || strings.EqualFold(ex, account)
	})
}

var (
	currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)
	zeroDecimalCCY  = map[string]bool{
		"BIF": true, "CLP": true, "DJF": true, "GNF": true, "ISK": true,
		"JPY": true, "KMF": true, "KRW": true, "MGA": true, "PYG": true,
		"RWF": true, "UGX": true, "VND": true, "VUV": true, "XAF": true,
		"XOF": true, "XPF": true,
	}
	threeDecimalCCY = map[string]bool{
		"BHD": true, "IQD": true, "JOD": true, "KWD": true, "LYD": true,
		"OMR": true, "TND": true,
	}
)

// CurrencyDecimals returns the ISO 4217 minor-unit decimal places for currency.
func CurrencyDecimals(currency string) int {
	switch {
	case zeroDecimalCCY[currency]:
		return 0
	case threeDecimalCCY[currency]:
		return 3
	default:
		return 2
	}
}

// FormatCost rounds micro-units half-up to the ISO 4217 minor unit of currency.
func FormatCost(micros int64, currency string) string {
	dec := CurrencyDecimals(currency)
	step := int64(1)
	for range 6 - dec {
		step *= 10
	}
	neg := micros < 0
	var mag uint64
	if neg {
		mag = uint64(-(micros + 1)) + 1
	} else {
		mag = uint64(micros)
	}
	ustep := uint64(step)
	rounded := (mag + ustep/2) / ustep
	var div uint64 = 1
	for range dec {
		div *= 10
	}
	whole := rounded / div
	frac := rounded % div
	var b strings.Builder
	if neg && rounded > 0 {
		b.WriteByte('-')
	}
	b.WriteString(strconv.FormatUint(whole, 10))
	if dec > 0 {
		b.WriteByte('.')
		fs := strconv.FormatUint(frac, 10)
		for range dec - len(fs) {
			b.WriteByte('0')
		}
		b.WriteString(fs)
	}
	return b.String()
}

// MulDivRoundHalfUp computes (a * b) / denom rounded half-up using 128-bit
// unsigned arithmetic, returning ok=false on invalid input or int64 overflow.
func MulDivRoundHalfUp(a, b, denom int64) (int64, bool) {
	if a < 0 || b < 0 || denom <= 0 {
		return 0, false
	}
	if a == 0 || b == 0 {
		return 0, true
	}
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	// Add denom/2 for half-up rounding without overflowing 128 bits.
	lo, carry := bits.Add64(lo, uint64(denom)/2, 0)
	hi, carry = bits.Add64(hi, 0, carry)
	if carry != 0 || hi >= uint64(denom) {
		return 0, false
	}
	q, _ := bits.Div64(hi, lo, uint64(denom))
	if q > uint64(1<<63-1) {
		return 0, false
	}
	return int64(q), true
}

// BillJob calculates the rounded billed duration (ms) and cost in micro-units
// for a started job with known executionMS >= 0 and rate per minute.
func (p Pricing) BillJob(executionMS int64, rate Rate) (billedMS int64, costMicros int64, ok bool) {
	if executionMS < 0 {
		return 0, 0, true
	}
	roundMS := p.EffectiveRoundTo().Milliseconds()
	minMS := p.EffectiveMinDuration().Milliseconds()
	if roundMS <= 0 {
		roundMS = 60_000
	}
	effectiveMS := max(executionMS, minMS)
	if effectiveMS > (1<<63-1)-(roundMS-1) {
		return 0, 0, false
	}
	billedMS = ((effectiveMS + roundMS - 1) / roundMS) * roundMS
	costMicros, ok = MulDivRoundHalfUp(billedMS, int64(rate), 60_000)
	if !ok {
		return 0, 0, false
	}
	return billedMS, costMicros, true
}

func (c *Server) validatePricing(bad func(string, ...any)) {
	p := c.Pricing
	hasRates := len(p.Rates) > 0
	if hasRates && p.Currency == "" {
		bad("pricing.currency: is required when pricing.rates is set")
	}
	if !hasRates {
		if p.Currency != "" {
			bad("pricing.rates: is required when pricing.currency is set")
		}
		if p.RoundTo != 0 {
			bad("pricing.round_to: requires pricing.rates")
		}
		if p.MinDuration != nil {
			bad("pricing.min_duration: requires pricing.rates")
		}
		if len(p.Exclude) > 0 {
			bad("pricing.exclude: requires pricing.rates")
		}
	}
	if p.Currency != "" && !currencyPattern.MatchString(p.Currency) {
		bad("pricing.currency: %q must be a 3-letter uppercase ISO 4217 code (e.g. USD, JPY, EUR)", p.Currency)
	}
	if p.RoundTo != 0 {
		d := p.RoundTo.D()
		if d < time.Second || d > time.Hour || d%time.Second != 0 {
			bad("pricing.round_to: must be whole seconds between 1s and 1h")
		}
	}
	if p.MinDuration != nil {
		d := p.MinDuration.D()
		if d < 0 || d > time.Hour || d%time.Second != 0 {
			bad("pricing.min_duration: must be whole seconds between 0s and 1h")
		}
	}
	for sizeName, rate := range p.Rates {
		if _, ok := c.Sizes[sizeName]; !ok {
			bad("pricing.rates: there is no size %q", sizeName)
		}
		if int64(rate) < 0 || int64(rate) > MaxRateMicros {
			bad("pricing.rates.%s: must be between 0 and 10000", sizeName)
		}
	}
	for i, ex := range p.Exclude {
		if ex == "" || ex != strings.TrimSpace(ex) {
			bad("pricing.exclude[%d]: must not be empty or have surrounding space", i)
			continue
		}
		if owner, repo, hasSlash := strings.Cut(ex, "/"); hasSlash {
			if owner == "" || repo == "" || strings.Contains(repo, "/") {
				bad("pricing.exclude[%d]: %q must be an owner or owner/repo", i, ex)
			}
		}
	}
}
