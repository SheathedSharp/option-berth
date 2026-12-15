package domain

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// TaxZone is one region's rate plus optional category treatments.
type TaxZone struct {
	Region           string         `json:"region"`
	RateBps          int            `json:"rate_bps"`
	CategoryOverrides map[string]int `json:"category_overrides,omitempty"`
	ExemptCategories []string       `json:"exempt_categories,omitempty"`
}

// EffectiveRate picks a category override, an exemption (0), or the region
// rate for one line.
func (z TaxZone) EffectiveRate(category string) int {
	if category == "" {
		return z.RateBps
	}
	for _, exempt := range z.ExemptCategories {
		if strings.EqualFold(exempt, category) {
			return 0
		}
	}
	if override, ok := z.CategoryOverrides[category]; ok {
		return override
	}
	return z.RateBps
}

// TaxTable is the validated configuration loaded from config/tax_tables.json.
type TaxTable struct {
	SchemaVersion int            `json:"schema_version"`
	DefaultRegion string         `json:"default_region"`
	Regions       map[string]int `json:"regions"`
	Zones         map[string]TaxZone `json:"zones,omitempty"`
}

// Validate enforces the schema contract: version >= 1, a default region that
// exists in regions, and rates in [0, 5000] basis points.
func (t TaxTable) Validate() error {
	if t.SchemaVersion < 1 {
		return errors.New("schema_version must be at least 1")
	}
	if len(t.Regions) == 0 {
		return errors.New("regions missing")
	}
	if strings.TrimSpace(t.DefaultRegion) == "" {
		return errors.New("default_region is required")
	}
	if _, ok := t.Regions[t.DefaultRegion]; !ok {
		return fmt.Errorf("default_region %s is not present in regions", t.DefaultRegion)
	}
	for region, rate := range t.Regions {
		if strings.TrimSpace(region) == "" {
			return errors.New("region key is empty")
		}
		if rate < 0 || rate > 5000 {
			return fmt.Errorf("region %s rate %d out of range", region, rate)
		}
	}
	for region, zone := range t.Zones {
		if _, exists := t.Regions[region]; !exists {
			// Zones may add category refinements; an unknown region would be a
			// configuration error that silently never applies.
			return fmt.Errorf("zone %s is not present in regions", region)
		}
		if zone.RateBps < 0 || zone.RateBps > 5000 {
			return fmt.Errorf("zone %s rate %d out of range", region, zone.RateBps)
		}
		for category, rate := range zone.CategoryOverrides {
			if category == "" || rate < 0 || rate > 5000 {
				return fmt.Errorf("zone %s category override %q is invalid", region, category)
			}
		}
	}
	return nil
}

// Regions returns sorted region codes.
func (t TaxTable) RegionsList() []string {
	regions := make([]string, 0, len(t.Regions))
	for region := range t.Regions {
		regions = append(regions, region)
	}
	sort.Strings(regions)
	return regions
}

// RateFor resolves the rate for a region, falling back to the default region
// when region is empty or unknown.
func (t TaxTable) RateFor(region string) (int, string, bool) {
	normalized := strings.TrimSpace(region)
	if normalized != "" {
		if rate, ok := t.Regions[normalized]; ok {
			return rate, normalized, true
		}
	}
	rate, ok := t.Regions[t.DefaultRegion]
	return rate, t.DefaultRegion, ok
}

// ZoneFor returns the category-aware zone for a region.
func (t TaxTable) ZoneFor(region string) TaxZone {
	normalized := strings.TrimSpace(region)
	if zone, ok := t.Zones[normalized]; ok {
		return zone
	}
	rate, resolved, _ := t.RateFor(region)
	return TaxZone{Region: resolved, RateBps: rate}
}

// TaxBreakdown contains the computed tax per category plus the total.
type TaxBreakdown struct {
	Region       string         `json:"region"`
	RateBps      int            `json:"rate_bps"`
	TaxableCents int            `json:"taxable_cents"`
	TaxCents     int            `json:"tax_cents"`
	ByCategory   map[string]int `json:"by_category,omitempty"`
}

// ComputeTax applies a region zone to a cart after a proportional discount.
// Discounts are allocated across distinct categories proportionally so
// category exemptions see the right taxable base.
func ComputeTax(table TaxTable, region string, cart Cart, discountCents int) TaxBreakdown {
	zone := table.ZoneFor(region)
	discount := discountCents
	if discount < 0 {
		discount = 0
	}
	subtotal := cart.Subtotal()
	if discount > subtotal {
		discount = subtotal
	}
	byCategory := map[string]int{}
	result := TaxBreakdown{Region: zone.Region, RateBps: zone.RateBps, ByCategory: byCategory}
	if subtotal == 0 {
		return result
	}
	for _, line := range cart.Lines {
		total := line.LineTotal()
		if total <= 0 {
			continue
		}
		// Allocate discount proportionally to this line.
		lineDiscount := 0
		if discount > 0 {
			lineDiscount = discount * total / subtotal
		}
		taxable := total - lineDiscount
		if taxable < 0 {
			taxable = 0
		}
		rate := zone.EffectiveRate(line.Category)
		tax := taxable * rate / 10000
		category := line.Category
		if category == "" {
			category = "uncategorized"
		}
		byCategory[category] += tax
		result.TaxableCents += taxable
		result.TaxCents += tax
	}
	return result
}
