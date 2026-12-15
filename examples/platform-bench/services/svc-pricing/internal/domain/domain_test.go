package domain_test

import (
	"testing"
	"time"

	"meridian/services/svc-pricing/internal/domain"
)

func TestCartOperations(t *testing.T) {
	cart := domain.NewCart("usd")
	keyboard := domain.LineItem{SKU: "sku-keyboard", Qty: 1, UnitPriceCents: 12900, Category: "peripherals", WeightGrams: 900}
	if err := cart.Add(keyboard); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := cart.Add(keyboard); err != nil {
		t.Fatalf("Add merge: %v", err)
	}
	if len(cart.Lines) != 1 || cart.Lines[0].Qty != 2 {
		t.Fatalf("lines = %+v", cart.Lines)
	}
	if cart.Subtotal() != 25800 || cart.ItemCount() != 2 {
		t.Fatalf("subtotal=%d count=%d", cart.Subtotal(), cart.ItemCount())
	}
	if cart.TotalWeightGrams() != 1800 {
		t.Fatalf("weight = %d", cart.TotalWeightGrams())
	}
	if err := cart.Add(domain.LineItem{SKU: "", Qty: 1}); err == nil {
		t.Fatal("empty sku should fail")
	}
	if err := cart.UpdateQty("sku-keyboard", 3); err != nil || cart.Lines[0].Qty != 3 {
		t.Fatalf("UpdateQty: %v", err)
	}
	if err := cart.UpdateQty("missing", 1); err == nil {
		t.Fatal("updating missing sku should fail")
	}
	if !cart.Remove("sku-keyboard") || len(cart.Lines) != 0 {
		t.Fatal("Remove did not empty the cart")
	}
	if cart.Remove("sku-keyboard") {
		t.Fatal("second remove should report false")
	}
}

func TestCartValidationAndClone(t *testing.T) {
	if err := (domain.Cart{}).Validate(); err == nil {
		t.Fatal("empty cart should be invalid")
	}
	if err := (domain.LineItem{SKU: "sku-dock", Qty: 0, UnitPriceCents: 100}).Validate(); err == nil {
		t.Fatal("zero qty should be invalid")
	}
	cart := domain.NewCart("USD", domain.LineItem{SKU: "sku-dock", Qty: 1, UnitPriceCents: 8900})
	clone := cart.Clone()
	clone.Lines[0].Qty = 9
	if cart.Lines[0].Qty != 1 {
		t.Fatal("Clone did not deep-copy lines")
	}
	cart.Lines = append(cart.Lines, domain.LineItem{SKU: "sku-stand", Qty: 1, UnitPriceCents: 4900, Category: "accessories"})
	if cats := cart.Categories(); len(cats) != 1 || cats[0] != "accessories" {
		t.Fatalf("Categories = %v", cats)
	}
}

func TestBundleEvaluation(t *testing.T) {
	rules := []domain.BundleRule{
		{ID: "desk-setup", SKUs: []string{"sku-keyboard", "sku-monitor"}, MinQty: 1, DiscountBps: 500, MaxDiscount: 2500},
		{ID: "call-kit", SKUs: []string{"sku-headset", "sku-webcam"}, MinQty: 1, DiscountBps: 400, MaxDiscount: 1500},
	}
	cart := domain.NewCart("USD",
		domain.LineItem{SKU: "sku-keyboard", Qty: 1, UnitPriceCents: 12900},
		domain.LineItem{SKU: "sku-monitor", Qty: 1, UnitPriceCents: 34900},
	)
	rule, discount := domain.EvaluateBundles(rules, cart)
	if rule.ID != "desk-setup" {
		t.Fatalf("rule = %+v", rule)
	}
	// 5% of 47800 = 2390, under the 2500 cap.
	if discount != 2390 {
		t.Fatalf("discount = %d", discount)
	}
	noMatch := domain.NewCart("USD", domain.LineItem{SKU: "sku-keyboard", Qty: 1, UnitPriceCents: 12900})
	if _, zero := domain.EvaluateBundles(rules, noMatch); zero != 0 {
		t.Fatalf("unexpected bundle discount %d", zero)
	}
	capped := domain.BundleRule{ID: "cap", SKUs: []string{"sku-keyboard", "sku-monitor"}, MinQty: 1, DiscountBps: 5000, MaxDiscount: 100}
	if got := capped.BundleDiscount(cart); got != 100 {
		t.Fatalf("capped discount = %d", got)
	}
}

func TestVolumeTiersAndDiscountStack(t *testing.T) {
	tiers := []domain.VolumeTier{
		{MinSubtotalCents: 50000, DiscountBps: 400, MaxDiscountCents: 4000},
		{MinSubtotalCents: 100000, DiscountBps: 600, MaxDiscountCents: 8000},
		{MinSubtotalCents: 1000000, DiscountBps: 900, MaxDiscountCents: 5000},
	}
	tier, discount := domain.TierDiscount(tiers, 120000)
	if tier.MinSubtotalCents != 100000 || discount != 7200 {
		t.Fatalf("tier=%+v discount=%d", tier, discount)
	}
	if _, zero := domain.TierDiscount(tiers, 100); zero != 0 {
		t.Fatalf("small subtotal discount = %d", zero)
	}
	stack := domain.DiscountStack{MaxTotalCents: 500}
	result := stack.Resolve(2000, []domain.Discount{
		{Code: "B", Kind: domain.DiscountFixedAmount, AmountCents: 400, Priority: 20},
		{Code: "A", Kind: domain.DiscountPercent, AmountCents: 900, Priority: 10, Exclusive: true},
	})
	if result.TotalCents != 500 || len(result.Applied) != 1 || result.Applied[0].Code != "A" {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Skipped) != 1 || result.Skipped[0].Code != "B" {
		t.Fatalf("skipped = %+v", result.Skipped)
	}
	if result.RemainingCents != 1500 {
		t.Fatalf("remaining = %d", result.RemainingCents)
	}
}

func TestLineAllocationSumsToDiscount(t *testing.T) {
	lines := []domain.LineItem{
		{SKU: "a", Qty: 1, UnitPriceCents: 100},
		{SKU: "b", Qty: 1, UnitPriceCents: 100},
		{SKU: "c", Qty: 1, UnitPriceCents: 100},
	}
	allocation := domain.LineAllocation(lines, 100)
	total := 0
	for _, value := range allocation {
		total += value
	}
	if total != 100 {
		t.Fatalf("allocation sum = %d (%v)", total, allocation)
	}
	if len(domain.LineAllocation(lines, 0)) != 0 {
		t.Fatal("zero discount should allocate nothing")
	}
}

func TestPromoCatalogAndEligibility(t *testing.T) {
	catalog := domain.DefaultPromoCatalog()
	eligibility := domain.EvaluatePromo(catalog, " promo_save10 ", 2000, nowForTest())
	if !eligibility.Eligible || eligibility.DiscountCents != 200 {
		t.Fatalf("eligibility = %+v", eligibility)
	}
	unknown := domain.EvaluatePromo(catalog, "PROMO_MYSTERY", 2000, nowForTest())
	if unknown.Eligible || unknown.Reason != "unknown promo code" {
		t.Fatalf("unknown = %+v", unknown)
	}
	small := domain.EvaluatePromo(catalog, "WELCOME5", 1000, nowForTest())
	if small.Eligible || small.Reason != "minimum subtotal not met" {
		t.Fatalf("small = %+v", small)
	}
	fixed := domain.EvaluatePromo(catalog, "WELCOME5", 3000, nowForTest())
	if !fixed.Eligible || fixed.DiscountCents != 500 {
		t.Fatalf("fixed = %+v", fixed)
	}
	if codes := catalog.Codes(); len(codes) != 2 || codes[0] != "PROMO_SAVE10" {
		t.Fatalf("codes = %v", codes)
	}
	if !(domain.PromoDefinition{Active: true}).IsActive(nowForTest()) {
		t.Fatal("active promo should be active")
	}
	if (domain.PromoDefinition{Active: false}).IsActive(nowForTest()) {
		t.Fatal("inactive promo should be inactive")
	}
}

func TestTaxTableValidationAndComputation(t *testing.T) {
	table := domain.TaxTable{
		SchemaVersion: 1,
		DefaultRegion: "US-CA",
		Regions:       map[string]int{"US-CA": 825, "US-OR": 0, "EU-DE": 1900},
		Zones: map[string]domain.TaxZone{
			"US-CA": {Region: "US-CA", RateBps: 825, ExemptCategories: []string{"food"}, CategoryOverrides: map[string]int{"digital": 400}},
		},
	}
	if err := table.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if rate, region, ok := table.RateFor(""); !ok || rate != 825 || region != "US-CA" {
		t.Fatalf("RateFor empty = %d %s %v", rate, region, ok)
	}
	if rate, _, _ := table.RateFor("UNKNOWN"); rate != 825 {
		t.Fatalf("RateFor unknown = %d", rate)
	}
	zone := table.ZoneFor("US-CA")
	if zone.EffectiveRate("digital") != 400 || zone.EffectiveRate("food") != 0 || zone.EffectiveRate("audio") != 825 {
		t.Fatalf("EffectiveRate mismatch: %+v", zone)
	}
	cart := domain.NewCart("USD",
		domain.LineItem{SKU: "a", Qty: 1, UnitPriceCents: 1000, Category: "audio"},
		domain.LineItem{SKU: "b", Qty: 1, UnitPriceCents: 1000, Category: "food"},
	)
	breakdown := domain.ComputeTax(table, "US-CA", cart, 0)
	if breakdown.TaxCents != 82 { // 1000*825/10000 = 82, food exempt
		t.Fatalf("breakdown = %+v", breakdown)
	}
	if breakdown.ByCategory["food"] != 0 {
		t.Fatalf("food category tax = %d", breakdown.ByCategory["food"])
	}
	bad := domain.TaxTable{SchemaVersion: 1, DefaultRegion: "US-CA", Regions: map[string]int{"US-NY": 888}}
	if err := bad.Validate(); err == nil {
		t.Fatal("default region missing from regions should fail validation")
	}
	bad2 := domain.TaxTable{SchemaVersion: 1, DefaultRegion: "US-CA", Regions: map[string]int{"US-CA": 9000}}
	if err := bad2.Validate(); err == nil {
		t.Fatal("out-of-range rate should fail validation")
	}
	if regions := table.RegionsList(); len(regions) != 3 || regions[0] != "EU-DE" {
		t.Fatalf("RegionsList = %v", regions)
	}
}

func TestCurrencyRatesAndFormatting(t *testing.T) {
	rates := domain.Rates{BaseCurrency: "USD", FX: map[string]float64{"USD": 1, "EUR": 0.92, "GBP": 0.79}}
	if err := rates.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	converted, err := rates.ConvertMinor(10000, "EUR")
	if err != nil || converted != 9200 {
		t.Fatalf("ConvertMinor = %d, %v", converted, err)
	}
	if _, err := rates.ConvertMinor(100, "JPY"); err == nil {
		t.Fatal("unsupported currency should fail")
	}
	if err := (domain.Rates{BaseCurrency: "USD", FX: map[string]float64{"EUR": 0.9}}).Validate(); err == nil {
		t.Fatal("missing base rate should fail")
	}
	if got := domain.FormatAmount(12950, "USD"); got != "USD 129.50" {
		t.Fatalf("FormatAmount = %q", got)
	}
	if got := domain.RoundToNearest(1234, 5); got != 1235 {
		t.Fatalf("RoundToNearest = %d", got)
	}
	line, err := domain.ConvertBreakdown(rates, domain.BreakdownLine{Currency: "USD", Subtotal: 1000, Discount: 100, Tax: 75, Total: 975}, "GBP")
	if err != nil || line.Currency != "GBP" || line.Total != 770 {
		t.Fatalf("ConvertBreakdown = %+v, %v", line, err)
	}
	if _, ok := domain.LookupCurrency("usd"); !ok || domain.NormalizeCurrency("") != "USD" {
		t.Fatal("currency lookup mismatch")
	}
}

func TestShippingEstimator(t *testing.T) {
	estimator := domain.DefaultShippingEstimator()
	cart := domain.NewCart("USD", domain.LineItem{SKU: "sku-keyboard", Qty: 2, UnitPriceCents: 12900, WeightGrams: 1200})
	standard := estimator.Estimate(cart, "standard", "US-CA")
	if standard.Carrier != "meridian-ground" || standard.BaseCents != 0 || standard.FreeOverCents != 15000 {
		t.Fatalf("standard = %+v", standard)
	}
	if standard.TotalCents <= 0 || standard.EstimatedDays < 1 {
		t.Fatalf("standard totals = %+v", standard)
	}
	express := estimator.Estimate(cart, "express", "EU-DE")
	if express.Carrier != "meridian-express" || express.BaseCents != 1200 || express.EstimatedDays != 6 {
		t.Fatalf("express = %+v", express)
	}
	zone := domain.ZoneForRegion("AP-SG")
	if !zone.Remote || zone.ZoneIndex != 6 {
		t.Fatalf("zone = %+v", zone)
	}
	small := domain.NewCart("USD", domain.LineItem{SKU: "sku-stand", Qty: 1, UnitPriceCents: 4900, WeightGrams: 100})
	paid := estimator.Estimate(small, "standard", "US-CA")
	if paid.BaseCents != 500 {
		t.Fatalf("paid base = %d", paid.BaseCents)
	}
}

func nowForTest() time.Time {
	return time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
}
