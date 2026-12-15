package policy

import (
	"meridian/services/svc-pricing/internal/domain"
)

// TaxCalculator applies a region's tax table to a cart.
type TaxCalculator struct {
	Table domain.TaxTable
}

// NewTaxCalculator constructs a calculator from a validated table.
func NewTaxCalculator(table domain.TaxTable) (*TaxCalculator, error) {
	if err := table.Validate(); err != nil {
		return nil, err
	}
	return &TaxCalculator{Table: table}, nil
}

// Rate resolves the effective basis-point rate for a region. An unknown or
// empty region falls back to the table's default region.
func (c *TaxCalculator) Rate(region string) int {
	if c == nil {
		return 0
	}
	rate, _, _ := c.Table.RateFor(region)
	return rate
}

// ResolvedRegion returns the region actually used for a requested region.
func (c *TaxCalculator) ResolvedRegion(region string) string {
	if c == nil {
		return ""
	}
	_, resolved, _ := c.Table.RateFor(region)
	return resolved
}

// SingleLineTax computes tax for the legacy single-line quote shape using the
// contract's floor-basis-point semantics.
func (c *TaxCalculator) SingleLineTax(taxableCents, rateBps int) int {
	if taxableCents <= 0 || rateBps <= 0 {
		return 0
	}
	return taxableCents * rateBps / 10000
}

// Breakdown computes category-aware tax after a discount.
func (c *TaxCalculator) Breakdown(region string, cart domain.Cart, discountCents int) domain.TaxBreakdown {
	return domain.ComputeTax(c.Table, region, cart, discountCents)
}

// InclusiveTax extracts the tax embedded in a tax-inclusive price at rateBps.
// Used by EU display-price previews; the contract quote path uses the
// exclusive calculation above.
func InclusiveTax(grossCents, rateBps int) int {
	if grossCents <= 0 || rateBps <= 0 {
		return 0
	}
	return grossCents * rateBps / (10000 + rateBps)
}
