package contracts

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Money is an integer minor-unit amount tagged with an ISO currency code.
// Arithmetic refuses to mix currencies: a mismatch is a programming error in
// the caller, not something to silently coerce.
type Money struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

// ErrCurrencyMismatch is returned when two Money values differ in currency.
var ErrCurrencyMismatch = errors.New("currency mismatch")

// NewMoney builds a Money value with the shared default currency when code is
// empty.
func NewMoney(amount int64, code string) Money {
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "" {
		code = DefaultCurrency
	}
	return Money{Amount: amount, Currency: code}
}

// Zero returns a zero amount in the given currency.
func Zero(code string) Money {
	return NewMoney(0, code)
}

// Add returns a+b or an error when currencies differ.
func (m Money) Add(other Money) (Money, error) {
	if other.Amount == 0 && other.Currency == "" {
		return m, nil
	}
	if m.Currency != other.Currency {
		return Money{}, fmt.Errorf("%w: %s + %s", ErrCurrencyMismatch, m.Currency, other.Currency)
	}
	return Money{Amount: m.Amount + other.Amount, Currency: m.Currency}, nil
}

// Sub returns m-other or an error when currencies differ.
func (m Money) Sub(other Money) (Money, error) {
	if other.Amount == 0 && other.Currency == "" {
		return m, nil
	}
	if m.Currency != other.Currency {
		return Money{}, fmt.Errorf("%w: %s - %s", ErrCurrencyMismatch, m.Currency, other.Currency)
	}
	return Money{Amount: m.Amount - other.Amount, Currency: m.Currency}, nil
}

// MulInt multiplies by a non-negative quantity.
func (m Money) MulInt(qty int64) Money {
	if qty < 0 {
		qty = 0
	}
	return Money{Amount: m.Amount * qty, Currency: m.Currency}
}

// PercentBpsFloor applies a basis-point rate with integer floor division. This
// matches the historical quote semantics used by the commerce contract.
func (m Money) PercentBpsFloor(bps int64) Money {
	return Money{Amount: AmountTimesBpsFloor(m.Amount, bps), Currency: m.Currency}
}

// PercentBpsRoundHalfUp applies a basis-point rate and rounds half away from
// zero, suitable for tax lines and fee presentation.
func (m Money) PercentBpsRoundHalfUp(bps int64) Money {
	return Money{Amount: AmountTimesBpsRoundHalfUp(m.Amount, bps), Currency: m.Currency}
}

// AmountTimesBpsFloor computes amount*bps/10000 with truncation toward zero.
func AmountTimesBpsFloor(amount, bps int64) int64 {
	return amount * bps / 10000
}

// AmountTimesBpsRoundHalfUp computes amount*bps/10000 rounded half away from
// zero using integer arithmetic to avoid float drift.
func AmountTimesBpsRoundHalfUp(amount, bps int64) int64 {
	negative := (amount < 0) != (bps < 0)
	product := amount * bps
	if product < 0 {
		product = -product
	}
	quotient := (product + 5000) / 10000
	if negative {
		return -quotient
	}
	return quotient
}

// FormatCents renders a minor-unit amount as a decimal string with two
// fractional digits, without a currency symbol.
func FormatCents(amount int64) string {
	sign := ""
	if amount < 0 {
		sign = "-"
		amount = -amount
	}
	return fmt.Sprintf("%s%d.%02d", sign, amount/100, amount%100)
}

// ParseCents parses a decimal amount such as "129.50" into minor units.
func ParseCents(raw string) (int64, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return 0, errors.New("empty amount")
	}
	sign := int64(1)
	if strings.HasPrefix(text, "-") {
		sign = -1
		text = text[1:]
	}
	parts := strings.Split(text, ".")
	if len(parts) > 2 {
		return 0, fmt.Errorf("invalid amount %q", raw)
	}
	whole := parts[0]
	if whole == "" {
		whole = "0"
	}
	major, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || major < 0 {
		return 0, fmt.Errorf("invalid amount %q", raw)
	}
	var minor int64
	if len(parts) == 2 {
		frac := parts[1]
		if len(frac) == 0 {
			return 0, fmt.Errorf("invalid amount %q", raw)
		}
		if len(frac) == 1 {
			frac += "0"
		}
		if len(frac) > 2 {
			return 0, fmt.Errorf("amount %q has more than two decimal places", raw)
		}
		minor, err = strconv.ParseInt(frac, 10, 64)
		if err != nil || minor < 0 {
			return 0, fmt.Errorf("invalid amount %q", raw)
		}
	}
	return sign * (major*100 + minor), nil
}

// Allocate splits total into parts proportional to weights without losing or
// inventing minor units. Remainders go to the earliest parts in weight order
// (ties keep input order); zero-weight parts receive zero.
func Allocate(total int64, weights []int64) []int64 {
	if len(weights) == 0 {
		return nil
	}
	clean := make([]int64, len(weights))
	var sum int64
	for i, w := range weights {
		if w < 0 {
			w = 0
		}
		clean[i] = w
		sum += w
	}
	out := make([]int64, len(weights))
	if sum == 0 {
		return out
	}
	type remainder struct {
		index int
		frac  int64
	}
	remainders := make([]remainder, 0, len(weights))
	var distributed int64
	for i, w := range clean {
		numerator := total * w
		base := numerator / sum
		rem := numerator % sum
		if rem < 0 {
			rem = -rem
		}
		out[i] = base
		distributed += base
		if w > 0 {
			remainders = append(remainders, remainder{index: i, frac: rem})
		}
	}
	leftover := total - distributed
	sort.SliceStable(remainders, func(i, j int) bool {
		if remainders[i].frac == remainders[j].frac {
			return remainders[i].index < remainders[j].index
		}
		return remainders[i].frac > remainders[j].frac
	})
	step := int64(1)
	if leftover < 0 {
		step = -1
		leftover = -leftover
	}
	for i := int64(0); i < leftover && len(remainders) > 0; i++ {
		out[remainders[i%int64(len(remainders))].index] += step
	}
	return out
}

// TaxFor computes tax on a taxable minor-unit amount at rate bps using the
// contract's floor semantics.
func TaxFor(taxableCents int64, rateBps int) int64 {
	return AmountTimesBpsFloor(taxableCents, int64(rateBps))
}

// ConvertCurrency converts a minor-unit amount using a decimal FX rate and
// rounds half up to the nearest minor unit. Rates must be positive.
func ConvertCurrency(amount int64, rate float64) (int64, error) {
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return 0, fmt.Errorf("invalid fx rate %v", rate)
	}
	scaled := float64(amount) * rate
	if scaled >= 0 {
		return int64(math.Floor(scaled + 0.5)), nil
	}
	return -int64(math.Floor(-scaled + 0.5)), nil
}

// MoneySum adds a slice of same-currency values.
func MoneySum(values ...Money) (Money, error) {
	if len(values) == 0 {
		return Zero(DefaultCurrency), nil
	}
	total := values[0]
	for _, value := range values[1:] {
		next, err := total.Add(value)
		if err != nil {
			return Money{}, err
		}
		total = next
	}
	return total, nil
}

// ClampNonNegative returns the amount when positive and zero otherwise.
func (m Money) ClampNonNegative() Money {
	if m.Amount < 0 {
		m.Amount = 0
	}
	return m
}
