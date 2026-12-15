package policy

import (
	"strings"

	"meridian/services/go-shared/contracts"
	"meridian/services/svc-pricing/internal/domain"
)

// QuoteResult is the wire shape for POST /quote. The field names and integer
// basis-point semantics are part of the Meridian commerce contract.
type QuoteResult struct {
	UnitPriceCents  int    `json:"unit_price_cents"`
	Qty             int    `json:"qty"`
	SubtotalCents   int    `json:"subtotal_cents"`
	DiscountCents   int    `json:"discount_cents"`
	TaxRateBps      int    `json:"tax_rate_bps"`
	TaxCents        int    `json:"tax_cents"`
	TotalCents      int    `json:"total_cents"`
	PromoCode       string `json:"promo_code"`
	PromoApplied    bool   `json:"promo_applied"`
	Currency        string `json:"currency"`
	ContractVersion string `json:"contract_version"`
}

// CalculateQuote applies promos and tax in basis points. This is the canonical
// single-line quote calculation shared by the HTTP handler and unit tests.
func CalculateQuote(unitPriceCents, qty int, promoCode string, taxRateBps int) QuoteResult {
	subtotal := unitPriceCents * qty
	discount := 0
	promoApplied := false
	normalized := NormalizePromo(promoCode)
	if matchedDiscount, matched := CalculateDiscount(normalized, subtotal); matched {
		discount = matchedDiscount
		promoApplied = true
	}
	taxable := subtotal - discount
	tax := taxable * taxRateBps / 10000
	total := taxable + tax
	return QuoteResult{
		UnitPriceCents:  unitPriceCents,
		Qty:             qty,
		SubtotalCents:   subtotal,
		DiscountCents:   discount,
		TaxRateBps:      taxRateBps,
		TaxCents:        tax,
		TotalCents:      total,
		PromoCode:       promoCode,
		PromoApplied:    promoApplied,
		Currency:        contracts.DefaultCurrency,
		ContractVersion: contracts.ContractVersion,
	}
}

// AppliedDiscount describes one discount line in a detailed quote breakdown.
type AppliedDiscount struct {
	Code   string `json:"code"`
	Source string `json:"source"`
	AmountCents int `json:"amount_cents"`
}

// LineQuote is the per-line pricing output in a detailed breakdown.
type LineQuote struct {
	SKU            string `json:"sku"`
	Name           string `json:"name,omitempty"`
	Qty            int    `json:"qty"`
	UnitPriceCents int    `json:"unit_price_cents"`
	LineTotalCents int    `json:"line_total_cents"`
	LineDiscountCents int `json:"line_discount_cents"`
	TaxableCents   int    `json:"taxable_cents"`
}

// DetailedQuote extends QuoteResult with per-line, per-discount and tax
// breakdowns. It is served on /quote/breakdown; /quote keeps the compact shape.
type DetailedQuote struct {
	QuoteResult
	Lines         []LineQuote       `json:"lines,omitempty"`
	Discounts     []AppliedDiscount `json:"discounts,omitempty"`
	TaxBreakdown  domain.TaxBreakdown `json:"tax_breakdown"`
	Shipping      *domain.ShippingOption `json:"shipping,omitempty"`
	Region        string            `json:"region,omitempty"`
}

// Engine evaluates cart-level quotes with stacking policy, region tax and
// optional shipping estimates.
type Engine struct {
	Catalog  *domain.PromoCatalog
	Tax      *TaxCalculator
	Stacking StackingPolicy
	Shipping domain.ShippingEstimator
}

// NewEngine builds an engine with default catalogs and the given tax table.
func NewEngine(table domain.TaxTable) (*Engine, error) {
	calc, err := NewTaxCalculator(table)
	if err != nil {
		return nil, err
	}
	return &Engine{
		Catalog:  domain.DefaultPromoCatalog(),
		Tax:      calc,
		Stacking: DefaultStackingPolicy(),
		Shipping: domain.DefaultShippingEstimator(),
	}, nil
}

// QuoteCart prices a multi-line cart. Promo eligibility follows the catalog;
// the legacy unknown-promo behavior returns no discount rather than an error.
func (e *Engine) QuoteCart(cart domain.Cart, promoCode, region, priority string) (DetailedQuote, error) {
	if err := cart.Validate(); err != nil {
		return DetailedQuote{}, err
	}
	subtotal := cart.Subtotal()
	rateBps := e.Tax.Rate(region)
	resolvedRegion := e.Tax.ResolvedRegion(region)

	normalized := NormalizePromo(promoCode)
	promoApplied := false
	var promoDiscount *domain.Discount
	if normalized != "" {
		if discount, matched := CalculateDiscount(normalized, subtotal); matched {
			promoApplied = true
			exclusive := false
			if def, ok := e.Catalog.Lookup(normalized); ok {
				exclusive = def.Exclusive
			}
			promoDiscount = &domain.Discount{
				Code: normalized, Kind: domain.DiscountPercent, AmountCents: discount,
				Priority: 10, Exclusive: exclusive, Source: "promo",
			}
		}
	}
	bundleRule, bundleAmount := BestBundle(cart)
	var bundleDiscount *domain.Discount
	if bundleAmount > 0 {
		bundleDiscount = &domain.Discount{
			Code: bundleRule.ID, Kind: domain.DiscountPercent, AmountCents: bundleAmount,
			Priority: 20, Source: "bundle",
		}
	}
	tier, tierAmount := BestTier(subtotal)
	var tierDiscount *domain.Discount
	if tierAmount > 0 {
		tierDiscount = &domain.Discount{
			Code: "volume-tier", Kind: domain.DiscountPercent, AmountCents: tierAmount,
			Priority: 30, Source: "tier",
		}
	}
	decision := e.Stacking.Stack(subtotal, promoDiscount, bundleDiscount, tierDiscount)
	discountCents := decision.TotalCents
	taxable := subtotal - discountCents
	if taxable < 0 {
		taxable = 0
	}
	taxBreakdown := e.Tax.Breakdown(region, cart, discountCents)
	taxCents := taxBreakdown.TaxCents
	total := taxable + taxCents

	allocation := domain.LineAllocation(cart.Lines, discountCents)
	lines := make([]LineQuote, 0, len(cart.Lines))
	for _, line := range cart.Lines {
		totalLine := line.LineTotal()
		lineDiscount := allocation[line.SKU]
		lines = append(lines, LineQuote{
			SKU: line.SKU, Name: line.Name, Qty: line.Qty,
			UnitPriceCents: line.UnitPriceCents, LineTotalCents: totalLine,
			LineDiscountCents: lineDiscount, TaxableCents: totalLine - lineDiscount,
		})
	}
	discounts := make([]AppliedDiscount, 0, len(decision.Applied))
	for _, applied := range decision.Applied {
		discounts = append(discounts, AppliedDiscount{
			Code: applied.Code, Source: applied.Source, AmountCents: applied.AmountCents,
		})
	}
	shipping := e.Shipping.Estimate(cart, priority, region)
	_ = tier
	out := DetailedQuote{
		QuoteResult: QuoteResult{
			UnitPriceCents:  lines[0].UnitPriceCents,
			Qty:             cart.ItemCount(),
			SubtotalCents:   subtotal,
			DiscountCents:   discountCents,
			TaxRateBps:      rateBps,
			TaxCents:        taxCents,
			TotalCents:      total,
			PromoCode:       promoCode,
			PromoApplied:    promoApplied,
			Currency:        cart.Currency,
			ContractVersion: contracts.ContractVersion,
		},
		Lines: lines, Discounts: discounts, TaxBreakdown: taxBreakdown,
		Shipping: &shipping, Region: resolvedRegion,
	}
	if out.Currency == "" {
		out.Currency = contracts.DefaultCurrency
	}
	return out, nil
}

// ValidatePromoCode is the policy facade for /promos/validate.
func (e *Engine) ValidatePromoCode(code string, subtotalCents int) PromoEligibility {
	return ValidatePromo(code, subtotalCents)
}

// SupportedCodes returns the allowlisted promo codes.
func SupportedCodes() []string {
	return append([]string(nil), PromoAllowlist...)
}

// DescribePromo returns a human-readable definition for a code, if known.
func (e *Engine) DescribePromo(code string) (domain.PromoDefinition, bool) {
	return e.Catalog.Lookup(NormalizePromo(code))
}

// JoinsPromoCodes renders the allowlist for diagnostics.
func JoinsPromoCodes() string {
	return strings.Join(PromoAllowlist, ", ")
}
