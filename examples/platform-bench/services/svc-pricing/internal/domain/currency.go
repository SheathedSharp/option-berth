package domain

import (
	"errors"
	"fmt"
	"strings"
)

// CurrencySpec describes a supported tender and its minor-unit precision.
type CurrencySpec struct {
	Code       string
	MinorUnits int
	Symbol     string
}

var supportedCurrencies = map[string]CurrencySpec{
	"USD": {Code: "USD", MinorUnits: 2, Symbol: "$"},
	"EUR": {Code: "EUR", MinorUnits: 2, Symbol: "EUR"},
	"GBP": {Code: "GBP", MinorUnits: 2, Symbol: "GBP"},
}

// NormalizeCurrency uppercases and trims a currency code, defaulting to USD.
func NormalizeCurrency(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "" {
		return "USD"
	}
	return code
}

// LookupCurrency returns the metadata for a currency code.
func LookupCurrency(code string) (CurrencySpec, bool) {
	spec, ok := supportedCurrencies[NormalizeCurrency(code)]
	return spec, ok
}

// SupportedCurrencies returns the supported codes in stable order.
func SupportedCurrencies() []string {
	return []string{"EUR", "GBP", "USD"}
}

// Rates is an FX table expressed against one base currency. Each fx entry is
// how many units of the target currency one base unit buys.
type Rates struct {
	BaseCurrency string             `json:"base_currency"`
	FX           map[string]float64 `json:"fx"`
}

// Validate checks the FX table for missing base and non-positive rates.
func (r Rates) Validate() error {
	base := NormalizeCurrency(r.BaseCurrency)
	if base == "" {
		return errors.New("base currency is required")
	}
	if len(r.FX) == 0 {
		return errors.New("fx table is empty")
	}
	if _, ok := r.FX[base]; !ok {
		return fmt.Errorf("fx table has no rate for base %s", base)
	}
	for code, rate := range r.FX {
		if code == "" {
			return errors.New("fx table contains an empty currency code")
		}
		if rate <= 0 {
			return fmt.Errorf("fx rate for %s must be positive", code)
		}
	}
	return nil
}

// Rate returns the conversion rate from the base to target.
func (r Rates) Rate(target string) (float64, bool) {
	target = NormalizeCurrency(target)
	if target == NormalizeCurrency(r.BaseCurrency) {
		return 1, true
	}
	rate, ok := r.FX[target]
	return rate, ok
}

// ConvertMinor converts a minor-unit amount between currencies using integer
// rounding half away from zero so totals stay deterministic across platforms.
func (r Rates) ConvertMinor(amount int64, target string) (int64, error) {
	if err := r.Validate(); err != nil {
		return 0, err
	}
	rate, ok := r.Rate(target)
	if !ok {
		return 0, fmt.Errorf("unsupported currency %s", target)
	}
	// Multiply by 1e6 and divide with explicit rounding to avoid binary float
	// surprises on half-cent boundaries.
	scaled := amount * int64(rate*1_000_000)
	if scaled >= 0 {
		return (scaled + 500_000) / 1_000_000, nil
	}
	return (scaled - 500_000) / 1_000_000, nil
}

// FormatAmount renders a minor-unit amount using the currency's precision.
func FormatAmount(amount int64, currency string) string {
	spec, ok := LookupCurrency(currency)
	if !ok {
		spec = CurrencySpec{Code: NormalizeCurrency(currency), MinorUnits: 2}
	}
	divisor := int64(1)
	if spec.MinorUnits >= 2 {
		for i := 0; i < spec.MinorUnits; i++ {
			divisor *= 10
		}
	}
	if spec.MinorUnits == 2 {
		return fmt.Sprintf("%s %d.%02d", spec.Code, amount/100, absInt(amount%100))
	}
	return fmt.Sprintf("%s %d", spec.Code, amount/divisor)
}

func absInt(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}

// RoundToNearest rounds a non-negative minor-unit amount to a step (for
// example 5-cent cash rounding increments). A step <= 1 leaves the value as is.
func RoundToNearest(amount, step int64) int64 {
	if step <= 1 {
		return amount
	}
	half := step / 2
	if amount >= 0 {
		return ((amount + half) / step) * step
	}
	return -(((-amount + half) / step) * step)
}

// BreakdownLine is one currency component in a multi-currency quote preview.
type BreakdownLine struct {
	Currency   string `json:"currency"`
	Subtotal   int64  `json:"subtotal"`
	Discount   int64  `json:"discount"`
	Tax        int64  `json:"tax"`
	Total      int64  `json:"total"`
	RateFromBase float64 `json:"rate_from_base"`
}

// ConvertBreakdown converts an entire quote breakdown to target currency.
func ConvertBreakdown(rates Rates, source BreakdownLine, target string) (BreakdownLine, error) {
	if err := rates.Validate(); err != nil {
		return BreakdownLine{}, err
	}
	rate, ok := rates.Rate(target)
	if !ok {
		return BreakdownLine{}, fmt.Errorf("unsupported currency %s", target)
	}
	out := BreakdownLine{Currency: NormalizeCurrency(target), RateFromBase: rate}
	var err error
	if out.Subtotal, err = rates.ConvertMinor(source.Subtotal, target); err != nil {
		return BreakdownLine{}, err
	}
	if out.Discount, err = rates.ConvertMinor(source.Discount, target); err != nil {
		return BreakdownLine{}, err
	}
	if out.Tax, err = rates.ConvertMinor(source.Tax, target); err != nil {
		return BreakdownLine{}, err
	}
	if out.Total, err = rates.ConvertMinor(source.Total, target); err != nil {
		return BreakdownLine{}, err
	}
	return out, nil
}
