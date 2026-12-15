package domain

import "sort"

// DiscountKind identifies how a discount amount is computed.
type DiscountKind string

const (
	DiscountPercent     DiscountKind = "percent"
	DiscountFixedAmount DiscountKind = "fixed"
	DiscountTier        DiscountKind = "tier"
)

// Discount is one resolved reduction applied to a cart subtotal.
type Discount struct {
	Code       string       `json:"code"`
	Kind       DiscountKind `json:"kind"`
	AmountCents int         `json:"amount_cents"`
	Priority   int          `json:"priority"`
	Exclusive  bool         `json:"exclusive"`
	Source     string       `json:"source"`
}

// VolumeTier grants a percentage discount once the cart subtotal reaches a
// threshold. Tiers are evaluated from highest threshold downwards.
type VolumeTier struct {
	MinSubtotalCents int `json:"min_subtotal_cents"`
	DiscountBps      int `json:"discount_bps"`
	MaxDiscountCents int `json:"max_discount_cents,omitempty"`
}

// EarnedTier returns the best qualifying tier for a subtotal, if any.
func EarnedTier(tiers []VolumeTier, subtotal int) (VolumeTier, bool) {
	sorted := append([]VolumeTier(nil), tiers...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].MinSubtotalCents > sorted[j].MinSubtotalCents
	})
	for _, tier := range sorted {
		if subtotal >= tier.MinSubtotalCents && tier.DiscountBps > 0 {
			return tier, true
		}
	}
	return VolumeTier{}, false
}

// TierDiscount computes the discount for a subtotal given tiers, capped by
// MaxDiscountCents when configured.
func TierDiscount(tiers []VolumeTier, subtotal int) (VolumeTier, int) {
	tier, ok := EarnedTier(tiers, subtotal)
	if !ok {
		return VolumeTier{}, 0
	}
	discount := subtotal * tier.DiscountBps / 10000
	if tier.MaxDiscountCents > 0 && discount > tier.MaxDiscountCents {
		discount = tier.MaxDiscountCents
	}
	if discount > subtotal {
		discount = subtotal
	}
	return tier, discount
}

// DiscountStack applies discounts in priority order while respecting
// exclusivity and never driving the payable subtotal below zero.
type DiscountStack struct {
	MaxTotalCents int
}

// Result summarizes what a DiscountStack kept and skipped.
type Result struct {
	Applied      []Discount `json:"applied"`
	Skipped      []Discount `json:"skipped"`
	TotalCents   int        `json:"total_discount_cents"`
	RemainingCents int      `json:"remaining_cents"`
}

// Resolve orders candidate discounts (priority asc, then code) and applies
// them greedily. Once an exclusive discount is applied, remaining lower
// priority discounts are skipped. Fixed discounts larger than the remaining
// amount are clamped to the remaining amount.
func (s DiscountStack) Resolve(subtotal int, candidates []Discount) Result {
	ordered := append([]Discount(nil), candidates...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Priority == ordered[j].Priority {
			return ordered[i].Code < ordered[j].Code
		}
		return ordered[i].Priority < ordered[j].Priority
	})
	limit := subtotal
	if s.MaxTotalCents > 0 && s.MaxTotalCents < limit {
		limit = s.MaxTotalCents
	}
	if limit < 0 {
		limit = 0
	}
	result := Result{}
	usedExclusive := false
	for _, candidate := range ordered {
		if candidate.AmountCents <= 0 {
			result.Skipped = append(result.Skipped, candidate)
			continue
		}
		if usedExclusive {
			result.Skipped = append(result.Skipped, candidate)
			continue
		}
		remaining := limit - result.TotalCents
		if remaining <= 0 {
			result.Skipped = append(result.Skipped, candidate)
			continue
		}
		applied := candidate
		if applied.AmountCents > remaining {
			applied.AmountCents = remaining
		}
		result.Applied = append(result.Applied, applied)
		result.TotalCents += applied.AmountCents
		if applied.Exclusive {
			usedExclusive = true
		}
	}
	result.RemainingCents = subtotal - result.TotalCents
	return result
}

// LineAllocation distributes a cart-level discount across lines proportionally
// to their line totals. The last line absorbs rounding remainders so the sum
// matches the discount exactly.
func LineAllocation(lines []LineItem, discount int) map[string]int {
	allocation := make(map[string]int, len(lines))
	if discount <= 0 || len(lines) == 0 {
		return allocation
	}
	subtotal := 0
	for _, line := range lines {
		subtotal += line.LineTotal()
	}
	if subtotal <= 0 {
		return allocation
	}
	allocated := 0
	for index, line := range lines {
		share := 0
		if index == len(lines)-1 {
			share = discount - allocated
		} else {
			share = discount * line.LineTotal() / subtotal
			allocated += share
		}
		if share < 0 {
			share = 0
		}
		allocation[line.SKU] += share
	}
	return allocation
}
