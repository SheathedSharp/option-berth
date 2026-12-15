package domain

import (
	"sort"
	"strings"
	"time"
)

// PromoKind distinguishes percentage and fixed-amount promotions.
type PromoKind string

const (
	PromoPercent PromoKind = "percent"
	PromoFixed   PromoKind = "fixed"
)

// PromoDefinition is the catalog entry for a promotion code.
type PromoDefinition struct {
	Code              string     `json:"code"`
	Kind              PromoKind  `json:"kind"`
	ValueBps          int        `json:"value_bps,omitempty"`
	FixedCents        int        `json:"fixed_cents,omitempty"`
	MinSubtotalCents  int        `json:"min_subtotal_cents,omitempty"`
	MaxDiscountCents  int        `json:"max_discount_cents,omitempty"`
	Exclusive         bool       `json:"exclusive"`
	Priority          int        `json:"priority"`
	StartsAt          *time.Time `json:"starts_at,omitempty"`
	EndsAt            *time.Time `json:"ends_at,omitempty"`
	Active            bool       `json:"active"`
	Description       string     `json:"description,omitempty"`
}

// NormalizePromoCode trims whitespace and upper-cases a promo code.
func NormalizePromoCode(raw string) string {
	return strings.ToUpper(strings.TrimSpace(raw))
}

// PromoCatalog is an immutable lookup of promotion definitions.
type PromoCatalog struct {
	definitions map[string]PromoDefinition
}

// NewPromoCatalog builds a catalog from definitions, ignoring duplicates by
// keeping the first occurrence so embedded defaults remain stable.
func NewPromoCatalog(definitions ...PromoDefinition) *PromoCatalog {
	catalog := &PromoCatalog{definitions: map[string]PromoDefinition{}}
	for _, definition := range definitions {
		code := NormalizePromoCode(definition.Code)
		if code == "" {
			continue
		}
		if _, exists := catalog.definitions[code]; exists {
			continue
		}
		definition.Code = code
		catalog.definitions[code] = definition
	}
	return catalog
}

// Lookup returns the definition for a normalized code.
func (c *PromoCatalog) Lookup(code string) (PromoDefinition, bool) {
	if c == nil {
		return PromoDefinition{}, false
	}
	definition, ok := c.definitions[NormalizePromoCode(code)]
	return definition, ok
}

// Codes returns known codes in stable sorted order.
func (c *PromoCatalog) Codes() []string {
	if c == nil {
		return nil
	}
	codes := make([]string, 0, len(c.definitions))
	for code := range c.definitions {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	return codes
}

// IsActive reports whether a definition is active at now.
func (d PromoDefinition) IsActive(now time.Time) bool {
	if !d.Active {
		return false
	}
	if d.StartsAt != nil && now.Before(*d.StartsAt) {
		return false
	}
	if d.EndsAt != nil && now.After(*d.EndsAt) {
		return false
	}
	return true
}

// DiscountFor computes the discount amount for a subtotal, returning zero when
// the threshold is not met. The result never exceeds the subtotal.
func (d PromoDefinition) DiscountFor(subtotal int) int {
	if subtotal <= 0 || subtotal < d.MinSubtotalCents {
		return 0
	}
	var discount int
	switch d.Kind {
	case PromoPercent:
		discount = subtotal * d.ValueBps / 10000
	case PromoFixed:
		discount = d.FixedCents
	default:
		discount = 0
	}
	if d.MaxDiscountCents > 0 && discount > d.MaxDiscountCents {
		discount = d.MaxDiscountCents
	}
	if discount > subtotal {
		discount = subtotal
	}
	if discount < 0 {
		discount = 0
	}
	return discount
}

// Eligibility explains whether a promo can apply to a cart at a given time.
type Eligibility struct {
	Eligible bool   `json:"eligible"`
	Code     string `json:"code"`
	Reason   string `json:"reason,omitempty"`
	DiscountCents int `json:"discount_cents"`
}

// EvaluatePromo checks a promo against a subtotal and clock.
func EvaluatePromo(catalog *PromoCatalog, rawCode string, subtotal int, now time.Time) Eligibility {
	code := NormalizePromoCode(rawCode)
	if code == "" {
		return Eligibility{Eligible: false, Code: "", Reason: "empty promo code"}
	}
	definition, ok := catalog.Lookup(code)
	if !ok {
		return Eligibility{Eligible: false, Code: code, Reason: "unknown promo code"}
	}
	if !definition.IsActive(now) {
		return Eligibility{Eligible: false, Code: code, Reason: "promo is not active"}
	}
	if subtotal < definition.MinSubtotalCents {
		return Eligibility{Eligible: false, Code: code, Reason: "minimum subtotal not met"}
	}
	discount := definition.DiscountFor(subtotal)
	if discount <= 0 {
		return Eligibility{Eligible: false, Code: code, Reason: "promo has no effect on this cart"}
	}
	return Eligibility{Eligible: true, Code: code, DiscountCents: discount}
}

// DefaultPromoCatalog returns the promotions shipped with the Meridian
// contract. Existing storefront flows rely on PROMO_SAVE10.
func DefaultPromoCatalog() *PromoCatalog {
	return NewPromoCatalog(
		PromoDefinition{
			Code:        "PROMO_SAVE10",
			Kind:        PromoPercent,
			ValueBps:    1000,
			Exclusive:   false,
			Priority:    10,
			Active:      true,
			Description: "10% off the cart subtotal",
		},
		PromoDefinition{
			Code:             "WELCOME5",
			Kind:             PromoFixed,
			FixedCents:       500,
			MinSubtotalCents: 2500,
			Exclusive:        true,
			Priority:         5,
			Active:           true,
			Description:      "$5 off orders over $25",
		},
	)
}
