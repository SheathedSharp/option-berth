package policy_test

import (
	"strings"
	"testing"

	"meridian/services/go-shared/contracts"
	"meridian/services/svc-pricing/internal/domain"
	"meridian/services/svc-pricing/internal/policy"
)

func testTaxTable() domain.TaxTable {
	return domain.TaxTable{
		SchemaVersion: 1,
		DefaultRegion: "US-CA",
		Regions:       map[string]int{"US-CA": 825, "US-NY": 888, "US-OR": 0, "EU-DE": 1900},
	}
}

func TestCalculateQuoteBase(t *testing.T) {
	got := policy.CalculateQuote(1000, 2, "", contracts.TaxRateBps)
	if got.SubtotalCents != 2000 || got.DiscountCents != 0 {
		t.Fatalf("subtotal=%d discount=%d", got.SubtotalCents, got.DiscountCents)
	}
	if got.TaxCents != 165 || got.TotalCents != 2165 {
		t.Fatalf("tax=%d total=%d", got.TaxCents, got.TotalCents)
	}
	if got.Currency != "USD" || got.ContractVersion != contracts.ContractVersion {
		t.Fatalf("quote metadata = %+v", got)
	}
}

func TestCalculateQuotePromoSave10(t *testing.T) {
	got := policy.CalculateQuote(1000, 2, "PROMO_SAVE10", contracts.TaxRateBps)
	if !got.PromoApplied || got.DiscountCents != 200 {
		t.Fatalf("promo not applied discount=%d", got.DiscountCents)
	}
	if got.TotalCents != 1948 {
		t.Fatalf("total=%d", got.TotalCents)
	}
	lower := policy.CalculateQuote(1000, 2, "  promo_save10 ", contracts.TaxRateBps)
	if !lower.PromoApplied || lower.DiscountCents != 200 {
		t.Fatalf("case-insensitive promo failed: %+v", lower)
	}
}

func TestCalculateQuoteUnknownPromo(t *testing.T) {
	got := policy.CalculateQuote(500, 1, "PROMO_MYSTERY", contracts.TaxRateBps)
	if got.PromoApplied || got.DiscountCents != 0 {
		t.Fatalf("unexpected discount")
	}
	if got.PromoCode != "PROMO_MYSTERY" {
		t.Fatalf("promo code echo = %q", got.PromoCode)
	}
}

func TestCalculateQuoteCustomTax(t *testing.T) {
	got := policy.CalculateQuote(100, 1, "", 1000)
	if got.TaxCents != 10 || got.TotalCents != 110 {
		t.Fatalf("tax=%d total=%d", got.TaxCents, got.TotalCents)
	}
}

func TestValidatePromo(t *testing.T) {
	empty := policy.ValidatePromo("", 1000)
	if !empty.Valid || empty.DiscountCents != 0 {
		t.Fatalf("empty promo = %+v", empty)
	}
	valid := policy.ValidatePromo("promo_save10", 25800)
	if !valid.Valid || valid.Code != "PROMO_SAVE10" || valid.DiscountCents != 2580 {
		t.Fatalf("valid promo = %+v", valid)
	}
	invalid := policy.ValidatePromo("PROMO_UNKNOWN", 1000)
	if invalid.Valid || !strings.Contains(invalid.Reason, "unsupported") {
		t.Fatalf("invalid promo = %+v", invalid)
	}
	if !policy.IsSupportedPromo("PROMO_SAVE10") || policy.IsSupportedPromo("PROMO_X") {
		t.Fatal("allowlist mismatch")
	}
	if got := policy.JoinsPromoCodes(); !strings.Contains(got, "PROMO_SAVE10") {
		t.Fatalf("JoinsPromoCodes = %q", got)
	}
}

func TestStackingPolicyRules(t *testing.T) {
	stacking := policy.DefaultStackingPolicy()
	promo := &domain.Discount{Code: "PROMO_SAVE10", AmountCents: 1000, Priority: 10, Exclusive: false, Source: "promo"}
	bundle := &domain.Discount{Code: "desk-setup", AmountCents: 500, Priority: 20, Source: "bundle"}
	tier := &domain.Discount{Code: "volume-tier", AmountCents: 400, Priority: 30, Source: "tier"}
	decision := stacking.Stack(10000, promo, bundle, tier)
	if decision.TotalCents != 1500 {
		t.Fatalf("decision = %+v", decision)
	}
	if len(decision.Applied) != 2 {
		t.Fatalf("applied = %+v", decision.Applied)
	}
	// Exclusive promo stops any further discount in DiscountStack.
	exclusivePromo := &domain.Discount{Code: "PROMO_SAVE10", AmountCents: 1000, Priority: 10, Exclusive: true, Source: "promo"}
	exclusive := stacking.Stack(10000, exclusivePromo, &domain.Discount{Code: "other", AmountCents: 100, Priority: 40}, nil)
	if len(exclusive.Applied) != 1 || len(exclusive.Skipped) != 1 {
		t.Fatalf("exclusive stack = %+v", exclusive)
	}
	allowAll := policy.StackingPolicy{AllowBundleWithPromo: true, AllowTierWithPromo: true, MaxCombinedBps: 100}
	noPromo := &domain.Discount{Code: "x", AmountCents: 0}
	capped := allowAll.Stack(10000, noPromo, &domain.Discount{Code: "b", AmountCents: 500}, &domain.Discount{Code: "t", AmountCents: 500})
	if capped.TotalCents != 100 {
		t.Fatalf("capped total = %d", capped.TotalCents)
	}
}

func TestEngineQuoteCart(t *testing.T) {
	engine, err := policy.NewEngine(testTaxTable())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	cart := domain.NewCart("USD", domain.LineItem{
		SKU: "sku-keyboard", Qty: 2, UnitPriceCents: 12900, Category: "peripherals", WeightGrams: 900,
	})
	quote, err := engine.QuoteCart(cart, "PROMO_SAVE10", "US-CA", "standard")
	if err != nil {
		t.Fatalf("QuoteCart: %v", err)
	}
	if quote.SubtotalCents != 25800 || quote.DiscountCents != 2580 {
		t.Fatalf("quote totals = %+v", quote)
	}
	if quote.TaxRateBps != 825 || quote.Region != "US-CA" {
		t.Fatalf("quote tax metadata = %+v", quote)
	}
	if quote.TaxCents != 1915 { // (25800-2580)*825/10000 = 1915
		t.Fatalf("tax = %d", quote.TaxCents)
	}
	if quote.TotalCents != 25800-2580+1915 {
		t.Fatalf("total = %d", quote.TotalCents)
	}
	if len(quote.Lines) != 1 || quote.Lines[0].LineDiscountCents != 2580 {
		t.Fatalf("lines = %+v", quote.Lines)
	}
	if quote.Shipping == nil || quote.Shipping.Carrier != "meridian-ground" {
		t.Fatalf("shipping = %+v", quote.Shipping)
	}
}

func TestEngineBundleAndTierStacking(t *testing.T) {
	engine, err := policy.NewEngine(testTaxTable())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	cart := domain.NewCart("USD",
		domain.LineItem{SKU: "sku-keyboard", Qty: 2, UnitPriceCents: 12900, Category: "peripherals"},
		domain.LineItem{SKU: "sku-monitor", Qty: 1, UnitPriceCents: 34900, Category: "displays"},
	)
	quote, err := engine.QuoteCart(cart, "", "US-OR", "express")
	if err != nil {
		t.Fatalf("QuoteCart: %v", err)
	}
	// Bundle desk-setup: 5% of (25800+34900=60700) = 3035 capped at 2500.
	// Volume tier at 50000: 4% = 2428 capped 4000. Both allowed without promo;
	// combined = 4928 under 2500 bps cap (15175).
	if quote.DiscountCents != 2500+2428 {
		t.Fatalf("discount = %d", quote.DiscountCents)
	}
	if quote.TaxCents != 0 || quote.TaxRateBps != 0 {
		t.Fatalf("oregon tax = %d rate=%d", quote.TaxCents, quote.TaxRateBps)
	}
	if quote.Shipping == nil || quote.Shipping.Carrier != "meridian-express" {
		t.Fatalf("shipping = %+v", quote.Shipping)
	}
	if len(quote.Discounts) != 2 {
		t.Fatalf("discounts = %+v", quote.Discounts)
	}
	if _, err := engine.QuoteCart(domain.Cart{}, "", "US-CA", ""); err == nil {
		t.Fatal("empty cart should be rejected")
	}
}

func TestTaxCalculatorHelpers(t *testing.T) {
	calc, err := policy.NewTaxCalculator(testTaxTable())
	if err != nil {
		t.Fatalf("NewTaxCalculator: %v", err)
	}
	if calc.Rate("US-NY") != 888 || calc.Rate("UNKNOWN") != 825 {
		t.Fatalf("Rate mismatch")
	}
	if calc.ResolvedRegion("") != "US-CA" || calc.ResolvedRegion("EU-DE") != "EU-DE" {
		t.Fatalf("ResolvedRegion mismatch")
	}
	if calc.SingleLineTax(2000, 825) != 165 || calc.SingleLineTax(-1, 825) != 0 {
		t.Fatalf("SingleLineTax mismatch")
	}
	if got := policy.InclusiveTax(10825, 825); got != 825 {
		t.Fatalf("InclusiveTax = %d", got)
	}
	if _, err := policy.NewTaxCalculator(domain.TaxTable{}); err == nil {
		t.Fatal("invalid table should fail")
	}
}

func TestEnginePromoDescriptionAndSupported(t *testing.T) {
	engine, _ := policy.NewEngine(testTaxTable())
	definition, ok := engine.DescribePromo("promo_save10")
	if !ok || definition.Code != "PROMO_SAVE10" {
		t.Fatalf("DescribePromo = %+v, %v", definition, ok)
	}
	if _, ok := engine.DescribePromo("missing"); ok {
		t.Fatal("unknown promo should not be described")
	}
	if codes := policy.SupportedCodes(); len(codes) != 2 {
		t.Fatalf("SupportedCodes = %v", codes)
	}
	if rule, amount := policy.BestBundle(domain.NewCart("USD",
		domain.LineItem{SKU: "sku-headset", Qty: 1, UnitPriceCents: 15900},
		domain.LineItem{SKU: "sku-webcam", Qty: 1, UnitPriceCents: 7900},
	)); rule.ID != "call-kit" || amount != 952 {
		t.Fatalf("BestBundle = %+v %d", rule, amount)
	}
	if _, amount := policy.BestTier(120000); amount != 7200 {
		t.Fatalf("BestTier = %d", amount)
	}
}
