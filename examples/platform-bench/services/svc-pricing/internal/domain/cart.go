package domain

import (
	"errors"
	"fmt"
	"strings"
)

// LineItem is one cart line: a SKU with quantity and optional unit price
// override for previews. Weight and category feed discount and tax rules.
type LineItem struct {
	SKU           string `json:"sku"`
	Name          string `json:"name,omitempty"`
	Qty           int    `json:"qty"`
	UnitPriceCents int   `json:"unit_price_cents"`
	Category      string `json:"category,omitempty"`
	WeightGrams   int    `json:"weight_grams,omitempty"`
}

// LineTotal returns qty * unit price guarding against negative quantities.
func (l LineItem) LineTotal() int {
	if l.Qty <= 0 || l.UnitPriceCents <= 0 {
		return 0
	}
	return l.Qty * l.UnitPriceCents
}

// Validate checks the line invariants before pricing.
func (l LineItem) Validate() error {
	if strings.TrimSpace(l.SKU) == "" {
		return errors.New("line item sku is required")
	}
	if l.Qty <= 0 {
		return fmt.Errorf("line %s qty must be positive", l.SKU)
	}
	if l.UnitPriceCents < 0 {
		return fmt.Errorf("line %s unit price must not be negative", l.SKU)
	}
	return nil
}

// Cart is the priced unit of work. Bundles let a set of SKUs activate a rule
// without mutating the individual lines.
type Cart struct {
	Currency string     `json:"currency"`
	Region   string     `json:"region"`
	Lines    []LineItem `json:"lines"`
}

// NewCart builds a cart with the default currency when empty.
func NewCart(currency string, lines ...LineItem) Cart {
	if strings.TrimSpace(currency) == "" {
		currency = "USD"
	}
	return Cart{Currency: strings.ToUpper(currency), Lines: append([]LineItem(nil), lines...)}
}

// Add appends a line or merges with an existing SKU line.
func (c *Cart) Add(item LineItem) error {
	if err := item.Validate(); err != nil {
		return err
	}
	for i := range c.Lines {
		if c.Lines[i].SKU == item.SKU && c.Lines[i].UnitPriceCents == item.UnitPriceCents {
			c.Lines[i].Qty += item.Qty
			return nil
		}
	}
	c.Lines = append(c.Lines, item)
	return nil
}

// Remove drops all lines for sku and reports whether any were removed.
func (c *Cart) Remove(sku string) bool {
	kept := c.Lines[:0]
	removed := false
	for _, line := range c.Lines {
		if line.SKU == sku {
			removed = true
			continue
		}
		kept = append(kept, line)
	}
	c.Lines = kept
	return removed
}

// UpdateQty changes a line quantity; zero removes the line.
func (c *Cart) UpdateQty(sku string, qty int) error {
	if qty < 0 {
		return errors.New("qty must not be negative")
	}
	for i, line := range c.Lines {
		if line.SKU != sku {
			continue
		}
		if qty == 0 {
			c.Lines = append(c.Lines[:i], c.Lines[i+1:]...)
			return nil
		}
		c.Lines[i].Qty = qty
		return nil
	}
	return fmt.Errorf("sku %s is not in the cart", sku)
}

// Subtotal sums line totals.
func (c Cart) Subtotal() int {
	total := 0
	for _, line := range c.Lines {
		total += line.LineTotal()
	}
	return total
}

// ItemCount returns the total unit count across lines.
func (c Cart) ItemCount() int {
	count := 0
	for _, line := range c.Lines {
		if line.Qty > 0 {
			count += line.Qty
		}
	}
	return count
}

// TotalWeightGrams sums line weights multiplied by quantity.
func (c Cart) TotalWeightGrams() int {
	total := 0
	for _, line := range c.Lines {
		if line.Qty > 0 && line.WeightGrams > 0 {
			total += line.Qty * line.WeightGrams
		}
	}
	return total
}

// Categories returns the distinct categories present in the cart, in line
// order, so facet rules remain deterministic.
func (c Cart) Categories() []string {
	seen := map[string]bool{}
	var out []string
	for _, line := range c.Lines {
		if line.Category == "" || seen[line.Category] {
			continue
		}
		seen[line.Category] = true
		out = append(out, line.Category)
	}
	return out
}

// Validate checks every line and rejects negative unit prices.
func (c Cart) Validate() error {
	if len(c.Lines) == 0 {
		return errors.New("cart has no lines")
	}
	if len(c.Lines) > 200 {
		return errors.New("cart has too many lines")
	}
	for _, line := range c.Lines {
		if err := line.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Clone returns a deep copy so pricing passes never mutate caller state.
func (c Cart) Clone() Cart {
	copyCart := c
	copyCart.Lines = append([]LineItem(nil), c.Lines...)
	return copyCart
}

// BundleRule describes a set of SKUs that qualifies for a percentage discount
// when every listed SKU is present in sufficient quantity.
type BundleRule struct {
	ID          string   `json:"id"`
	SKUs        []string `json:"skus"`
	MinQty      int      `json:"min_qty_per_sku"`
	DiscountBps int      `json:"discount_bps"`
	MaxDiscount int      `json:"max_discount_cents,omitempty"`
}

// Matches reports whether the cart satisfies the bundle composition.
func (r BundleRule) Matches(cart Cart) bool {
	if len(r.SKUs) < 2 || r.DiscountBps <= 0 {
		return false
	}
	wanted := r.MinQty
	if wanted <= 0 {
		wanted = 1
	}
	present := map[string]int{}
	for _, line := range cart.Lines {
		present[line.SKU] += line.Qty
	}
	for _, sku := range r.SKUs {
		if present[sku] < wanted {
			return false
		}
	}
	return true
}

// BundleDiscount computes the discount on the sum of the matching SKUs' line
// totals, capped at MaxDiscount when non-zero.
func (r BundleRule) BundleDiscount(cart Cart) int {
	if !r.Matches(cart) {
		return 0
	}
	inBundle := map[string]bool{}
	for _, sku := range r.SKUs {
		inBundle[sku] = true
	}
	base := 0
	for _, line := range cart.Lines {
		if inBundle[line.SKU] {
			base += line.LineTotal()
		}
	}
	discount := base * r.DiscountBps / 10000
	if r.MaxDiscount > 0 && discount > r.MaxDiscount {
		discount = r.MaxDiscount
	}
	return discount
}

// EvaluateBundles returns the best single bundle discount for a cart. Carrying
// two overlapping bundles would let one SKU discount twice, which the contract
// forbids; callers that want more can pass explicit non-overlapping rules.
func EvaluateBundles(rules []BundleRule, cart Cart) (BundleRule, int) {
	var best BundleRule
	bestDiscount := 0
	for _, rule := range rules {
		if discount := rule.BundleDiscount(cart); discount > bestDiscount {
			best = rule
			bestDiscount = discount
		}
	}
	return best, bestDiscount
}
