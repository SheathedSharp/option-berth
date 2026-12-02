package main

import (
	"testing"

	"meridian/services/go-shared/contracts"
)

func TestCalculateQuoteBase(t *testing.T) {
	got := CalculateQuote(1000, 2, "", contracts.TaxRateBps)
	if got.SubtotalCents != 2000 || got.DiscountCents != 0 {
		t.Fatalf("subtotal=%d discount=%d", got.SubtotalCents, got.DiscountCents)
	}
	if got.TaxCents != 165 || got.TotalCents != 2165 {
		t.Fatalf("tax=%d total=%d", got.TaxCents, got.TotalCents)
	}
}

func TestCalculateQuotePromoSave10(t *testing.T) {
	got := CalculateQuote(1000, 2, "PROMO_SAVE10", contracts.TaxRateBps)
	if !got.PromoApplied || got.DiscountCents != 200 {
		t.Fatalf("promo not applied discount=%d", got.DiscountCents)
	}
	if got.TotalCents != 1948 {
		t.Fatalf("total=%d", got.TotalCents)
	}
}

func TestCalculateQuoteUnknownPromo(t *testing.T) {
	got := CalculateQuote(500, 1, "PROMO_MYSTERY", contracts.TaxRateBps)
	if got.PromoApplied || got.DiscountCents != 0 {
		t.Fatalf("unexpected discount")
	}
}

func TestCalculateQuoteCustomTax(t *testing.T) {
	got := CalculateQuote(100, 1, "", 1000)
	if got.TaxCents != 10 || got.TotalCents != 110 {
		t.Fatalf("tax=%d total=%d", got.TaxCents, got.TotalCents)
	}
}