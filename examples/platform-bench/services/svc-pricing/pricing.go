package main

import (
	"strings"

	"meridian/services/go-shared/contracts"
)

// QuoteResult is the wire shape for POST /quote.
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

// CalculateQuote applies promos and tax in basis points.
func CalculateQuote(unitPriceCents, qty int, promoCode string, taxRateBps int) QuoteResult {
	subtotal := unitPriceCents * qty
	discount := 0
	promoApplied := false
	normalized := strings.ToUpper(strings.TrimSpace(promoCode))
	if normalized == "PROMO_SAVE10" {
		discount = subtotal * 10 / 100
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