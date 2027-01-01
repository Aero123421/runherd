package config

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestRateParsing(t *testing.T) {
	valid := []struct {
		yaml string
		want Rate
		str  string
	}{
		{`rate: "0.016"`, 16_000, "0.016"},
		{`rate: 0.016`, 16_000, "0.016"},
		{`rate: "0"`, 0, "0"},
		{`rate: 0`, 0, "0"},
		{`rate: "1.234567"`, 1_234_567, "1.234567"},
		{`rate: "10000"`, Rate(10_000 * RateScale), "10000"},
		{`rate: "10000.000000"`, Rate(10_000 * RateScale), "10000"},
		{`rate: "0.0000010"`, 1, "0.000001"},
		{`rate: "25"`, Rate(25 * RateScale), "25"},
	}
	for _, tc := range valid {
		var doc struct {
			Rate Rate `yaml:"rate"`
		}
		if err := decode([]byte(tc.yaml), &doc); err != nil {
			t.Errorf("%s: unexpected error: %v", tc.yaml, err)
			continue
		}
		if doc.Rate != tc.want {
			t.Errorf("%s: got %d, want %d", tc.yaml, doc.Rate, tc.want)
		}
		if doc.Rate.String() != tc.str {
			t.Errorf("%s: String() = %q, want %q", tc.yaml, doc.Rate.String(), tc.str)
		}
	}

	invalid := []string{
		`rate: "-0.01"`,
		`rate: "+0.01"`,
		`rate: "1e-3"`,
		`rate: 1e-3`,
		`rate: "NaN"`,
		`rate: "Inf"`,
		`rate: "0.0000001"`,
		`rate: "10000.000001"`,
		`rate: ""`,
		`rate: "0."`,
		`rate: " 0.01"`,
		`rate: "0.01 "`,
		`rate: true`,
		`rate: []`,
	}
	for _, raw := range invalid {
		var doc struct {
			Rate Rate `yaml:"rate"`
		}
		if err := decode([]byte(raw), &doc); err == nil {
			t.Errorf("%s: expected error, got %d", raw, doc.Rate)
		}
	}
}

func TestPricingValidation(t *testing.T) {
	base := func() Server {
		return Server{
			DataDir: t.TempDir(),
			Sizes: map[string]Size{
				"runherd-linux": {CPU: 2, Memory: 4 * GiB, Disk: 64 * GiB},
			},
		}
	}

	t.Run("default disabled", func(t *testing.T) {
		c := base()
		if err := c.Finish(); err != nil {
			t.Fatal(err)
		}
		if c.Pricing.Enabled() {
			t.Fatal("pricing should be disabled by default")
		}
	})

	t.Run("omitted vs zero min_duration", func(t *testing.T) {
		c := base()
		c.Pricing = Pricing{
			Currency: "USD",
			RoundTo:  Duration(30 * time.Second),
			Rates:    map[string]Rate{"runherd-linux": 1000},
		}
		if err := c.Finish(); err != nil {
			t.Fatal(err)
		}
		if got := c.Pricing.EffectiveMinDuration(); got != 30*time.Second {
			t.Fatalf("omitted min_duration = %v, want 30s", got)
		}
		zero := Duration(0)
		c.Pricing.MinDuration = &zero
		if err := c.Finish(); err != nil {
			t.Fatal(err)
		}
		if got := c.Pricing.EffectiveMinDuration(); got != 0 {
			t.Fatalf("explicit zero min_duration = %v, want 0", got)
		}
	})

	cases := []struct {
		name string
		edit func(*Pricing)
		want string
	}{
		{"missing currency", func(p *Pricing) { p.Rates = map[string]Rate{"runherd-linux": 1} }, "pricing.currency"},
		{"currency without rates", func(p *Pricing) { p.Currency = "USD" }, "pricing.rates"},
		{"round_to without rates", func(p *Pricing) { p.RoundTo = Duration(30 * time.Second) }, "pricing.round_to: requires pricing.rates"},
		{"min_duration without rates", func(p *Pricing) { d := Duration(0); p.MinDuration = &d }, "pricing.min_duration: requires pricing.rates"},
		{"exclude without rates", func(p *Pricing) { p.Exclude = []string{"acme/docs"} }, "pricing.exclude: requires pricing.rates"},
		{"lowercase currency", func(p *Pricing) { p.Currency = "usd"; p.Rates = map[string]Rate{"runherd-linux": 1} }, "ISO 4217"},
		{"unknown size", func(p *Pricing) { p.Currency = "USD"; p.Rates = map[string]Rate{"nope": 1} }, "no size"},
		{"round_to too small", func(p *Pricing) {
			p.Currency = "USD"
			p.Rates = map[string]Rate{"runherd-linux": 1}
			p.RoundTo = Duration(500 * time.Millisecond)
		}, "pricing.round_to"},
		{"round_to fractional seconds", func(p *Pricing) {
			p.Currency = "USD"
			p.Rates = map[string]Rate{"runherd-linux": 1}
			p.RoundTo = Duration(1500 * time.Millisecond)
		}, "pricing.round_to"},
		{"round_to too large", func(p *Pricing) {
			p.Currency = "USD"
			p.Rates = map[string]Rate{"runherd-linux": 1}
			p.RoundTo = Duration(2 * time.Hour)
		}, "pricing.round_to"},
		{"min_duration too large", func(p *Pricing) {
			d := Duration(2 * time.Hour)
			p.Currency = "USD"
			p.Rates = map[string]Rate{"runherd-linux": 1}
			p.MinDuration = &d
		}, "pricing.min_duration"},
		{"min_duration fractional", func(p *Pricing) {
			d := Duration(1500 * time.Millisecond)
			p.Currency = "USD"
			p.Rates = map[string]Rate{"runherd-linux": 1}
			p.MinDuration = &d
		}, "pricing.min_duration"},
		{"empty exclude", func(p *Pricing) {
			p.Currency = "USD"
			p.Rates = map[string]Rate{"runherd-linux": 1}
			p.Exclude = []string{""}
		}, "pricing.exclude"},
		{"bad exclude slash", func(p *Pricing) {
			p.Currency = "USD"
			p.Rates = map[string]Rate{"runherd-linux": 1}
			p.Exclude = []string{"a/b/c"}
		}, "pricing.exclude"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base()
			tc.edit(&c.Pricing)
			err := c.Finish()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestPricingArithmeticAndFormatting(t *testing.T) {
	if got := FormatCost(1_234_567, "USD"); got != "1.23" {
		t.Fatalf("USD format = %q", got)
	}
	if got := FormatCost(1_235_000, "USD"); got != "1.24" {
		t.Fatalf("USD half-up = %q", got)
	}
	if got := FormatCost(1850_500_000, "JPY"); got != "1851" {
		t.Fatalf("JPY half-up = %q", got)
	}
	if got := FormatCost(1_234_500, "KWD"); got != "1.235" {
		t.Fatalf("KWD half-up = %q", got)
	}
	if got := FormatCost(0, "JPY"); got != "0" {
		t.Fatalf("JPY zero = %q", got)
	}
	if got := FormatCost(90_000, "USD"); got != "0.09" {
		t.Fatalf("USD leading zero frac = %q", got)
	}
	if got := FormatCost(5_000, "KWD"); got != "0.005" {
		t.Fatalf("KWD leading zero frac = %q", got)
	}

	if _, ok := MulDivRoundHalfUp(math.MaxInt64, math.MaxInt64, 60_000); ok {
		t.Fatal("expected overflow detection")
	}

	p := Pricing{Currency: "USD", RoundTo: Duration(time.Minute), Rates: map[string]Rate{"linux": 16_000}}
	bm, cm, ok := p.BillJob(12_000, 16_000)
	if !ok || bm != 60_000 || cm != 16_000 {
		t.Fatalf("12s @1m = (%d, %d, %v)", bm, cm, ok)
	}
	// Known-zero execution duration on a started job bills min_duration.
	bm, cm, ok = p.BillJob(0, 16_000)
	if !ok || bm != 60_000 || cm != 16_000 {
		t.Fatalf("0s @1m min 1m = (%d, %d, %v)", bm, cm, ok)
	}
	bm, cm, ok = p.BillJob(61_000, 16_000)
	if !ok || bm != 120_000 || cm != 32_000 {
		t.Fatalf("61s @1m = (%d, %d, %v)", bm, cm, ok)
	}

	zero := Duration(0)
	p2 := Pricing{Currency: "USD", RoundTo: Duration(time.Second), MinDuration: &zero}
	bm, cm, ok = p2.BillJob(12_000, 10_000)
	if !ok || bm != 12_000 || cm != 2_000 {
		t.Fatalf("12s @1s min 0s = (%d, %d, %v)", bm, cm, ok)
	}
	bm, cm, ok = p2.BillJob(0, 10_000)
	if !ok || bm != 0 || cm != 0 {
		t.Fatalf("0s @1s min 0s = (%d, %d, %v)", bm, cm, ok)
	}

	p3 := Pricing{Exclude: []string{"Acme", "other/Public-Docs"}}
	for _, tc := range []struct {
		repo string
		want bool
	}{
		{"acme/web", true},
		{"ACME/api", true},
		{"other/public-docs", true},
		{"other/private", false},
		{"acme-two/web", false},
	} {
		if got := p3.ExcludesRepo(tc.repo); got != tc.want {
			t.Errorf("ExcludesRepo(%q) = %v, want %v", tc.repo, got, tc.want)
		}
	}
}
