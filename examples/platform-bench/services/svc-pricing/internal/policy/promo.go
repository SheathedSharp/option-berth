package policy

import "strings"

// PromoAllowlist is the set of promotional codes the pricing policy
// recognizes. Keep it aligned with svc-orders' supported promo list.
var PromoAllowlist = []string{"", "PROMO_SAVE10"}

// NormalizePromo uppercases and trims a promo code for matching.
func NormalizePromo(raw string) string {
	return strings.ToUpper(strings.TrimSpace(raw))
}

// IsSupportedPromo reports whether the normalized code is in the allowlist.
func IsSupportedPromo(code string) bool {
	normalized := NormalizePromo(code)
	if normalized == "" {
		return true
	}
	for _, allowed := range PromoAllowlist {
		if allowed != "" && allowed == normalized {
			return true
		}
	}
	return false
}

// CalculateDiscount returns the merchant-funded discount in cents for a
// normalized promo code and a cart subtotal. The second result reports whether
// the code matched a known promotion.
func CalculateDiscount(normalized string, subtotalCents int) (int, bool) {
	if subtotalCents <= 0 {
		return 0, false
	}
	switch normalized {
	case "PROMO_SAVE10":
		return subtotalCents * 10 / 100, true
	}
	return 0, false
}

// PromoEligibility is the structured result returned by ValidatePromo.
type PromoEligibility struct {
	Valid          bool   `json:"valid"`
	Code           string `json:"code"`
	Reason         string `json:"reason,omitempty"`
	DiscountCents  int    `json:"discount_cents"`
	MinSubtotal    int    `json:"min_subtotal_cents,omitempty"`
}

// PromoRule captures optional eligibility constraints beyond code membership.
type PromoRule struct {
	Code            string
	MinSubtotalCents int
	MaxDiscountCents int
	Exclusive       bool
}

// PromoRules is the rule table consulted by ValidatePromo.
var PromoRules = map[string]PromoRule{
	"PROMO_SAVE10": {Code: "PROMO_SAVE10", MinSubtotalCents: 1, MaxDiscountCents: 0, Exclusive: false},
}

// ValidatePromo checks membership, rules and computes the discount for a
// subtotal. An empty code is valid and yields no discount.
func ValidatePromo(rawCode string, subtotalCents int) PromoEligibility {
	normalized := NormalizePromo(rawCode)
	if normalized == "" {
		return PromoEligibility{Valid: true, Code: "", DiscountCents: 0}
	}
	if !IsSupportedPromo(normalized) {
		return PromoEligibility{Valid: false, Code: normalized, Reason: "unsupported promo code"}
	}
	rule, ok := PromoRules[normalized]
	if ok && subtotalCents > 0 && subtotalCents < rule.MinSubtotalCents {
		return PromoEligibility{
			Valid: false,
			Code: normalized,
			Reason: "minimum subtotal not met",
			MinSubtotal: rule.MinSubtotalCents,
		}
	}
	discount, matched := CalculateDiscount(normalized, subtotalCents)
	if !matched {
		return PromoEligibility{Valid: false, Code: normalized, Reason: "unsupported promo code"}
	}
	if rule.MaxDiscountCents > 0 && discount > rule.MaxDiscountCents {
		discount = rule.MaxDiscountCents
	}
	return PromoEligibility{Valid: true, Code: normalized, DiscountCents: discount}
}
