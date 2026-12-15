package policy

import "meridian/services/svc-pricing/internal/domain"

// StackingPolicy decides which discounts may combine with a promo code.
type StackingPolicy struct {
	AllowBundleWithPromo bool
	AllowTierWithPromo   bool
	MaxCombinedBps       int
}

// DefaultStackingPolicy forbids promo stacking with automatic volume tiers
// while allowing a single bundle discount alongside a promo.
func DefaultStackingPolicy() StackingPolicy {
	return StackingPolicy{
		AllowBundleWithPromo: true,
		AllowTierWithPromo:   false,
		MaxCombinedBps:       2500,
	}
}

// StackDecision records why candidates were kept or skipped.
type StackDecision struct {
	Candidates []domain.Discount `json:"candidates"`
	Applied    []domain.Discount `json:"applied"`
	Skipped    []domain.Discount `json:"skipped"`
	TotalCents int               `json:"total_cents"`
}

// Stack combines a promotional discount with optional bundle and volume tier
// discounts under the policy's exclusivity rules. Discounts are applied
// highest-priority first through domain.DiscountStack so clamping stays in one
// place.
func (p StackingPolicy) Stack(subtotal int, promo *domain.Discount, bundle *domain.Discount, tier *domain.Discount) StackDecision {
	var candidates []domain.Discount
	if promo != nil && promo.AmountCents > 0 {
		candidates = append(candidates, *promo)
	}
	if bundle != nil && bundle.AmountCents > 0 {
		if promo == nil || p.AllowBundleWithPromo {
			candidates = append(candidates, *bundle)
		}
	}
	if tier != nil && tier.AmountCents > 0 {
		if promo == nil || p.AllowTierWithPromo {
			candidates = append(candidates, *tier)
		}
	}
	maxTotal := subtotal
	if p.MaxCombinedBps > 0 {
		capCents := subtotal * p.MaxCombinedBps / 10000
		if capCents < maxTotal {
			maxTotal = capCents
		}
	}
	stack := domain.DiscountStack{MaxTotalCents: maxTotal}
	resolved := stack.Resolve(subtotal, candidates)
	return StackDecision{
		Candidates: candidates,
		Applied:    resolved.Applied,
		Skipped:    resolved.Skipped,
		TotalCents: resolved.TotalCents,
	}
}

// BundleRules are the default cross-sell bundle definitions.
func DefaultBundleRules() []domain.BundleRule {
	return []domain.BundleRule{
		{
			ID:          "desk-setup",
			SKUs:        []string{"sku-keyboard", "sku-monitor"},
			MinQty:      1,
			DiscountBps: 500,
			MaxDiscount: 2500,
		},
		{
			ID:          "call-kit",
			SKUs:        []string{"sku-headset", "sku-webcam"},
			MinQty:      1,
			DiscountBps: 400,
			MaxDiscount: 1500,
		},
	}
}

// DefaultVolumeTiers rewards larger carts automatically.
func DefaultVolumeTiers() []domain.VolumeTier {
	return []domain.VolumeTier{
		{MinSubtotalCents: 50000, DiscountBps: 400, MaxDiscountCents: 4000},
		{MinSubtotalCents: 100000, DiscountBps: 600, MaxDiscountCents: 8000},
	}
}

// BestBundle returns the highest-value bundle discount for the cart.
func BestBundle(cart domain.Cart) (domain.BundleRule, int) {
	return domain.EvaluateBundles(DefaultBundleRules(), cart)
}

// BestTier returns the highest-value volume tier discount for a subtotal.
func BestTier(subtotal int) (domain.VolumeTier, int) {
	return domain.TierDiscount(DefaultVolumeTiers(), subtotal)
}
