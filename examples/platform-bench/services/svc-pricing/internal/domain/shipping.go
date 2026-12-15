package domain

import "strings"

// ShippingOption describes a delivery tier estimate attached to a quote.
type ShippingOption struct {
	Code             string `json:"code"`
	Carrier          string `json:"carrier"`
	ServiceLevel     string `json:"service_level"`
	BaseCents        int    `json:"base_cents"`
	PerKgCents       int    `json:"per_kg_cents"`
	FuelSurchargeBps int    `json:"fuel_surcharge_bps"`
	EstimatedDays    int    `json:"estimated_days"`
	TotalCents       int    `json:"total_cents"`
	FreeOverCents    int    `json:"free_over_cents,omitempty"`
}

// ShippingZone groups regions into delivery cost zones.
type ShippingZone struct {
	Name      string `json:"name"`
	ZoneIndex int    `json:"zone_index"`
	Remote    bool   `json:"remote"`
}

// shippingZoneMap maps region prefixes to delivery zones.
var shippingZoneMap = map[string]ShippingZone{
	"US-CA": {Name: "us-west", ZoneIndex: 1},
	"US-OR": {Name: "us-west", ZoneIndex: 1},
	"US-WA": {Name: "us-west", ZoneIndex: 1},
	"US-NY": {Name: "us-east", ZoneIndex: 2},
	"US-TX": {Name: "us-central", ZoneIndex: 2},
	"EU-DE": {Name: "eu-central", ZoneIndex: 4},
	"EU-FR": {Name: "eu-west", ZoneIndex: 4},
	"AP-SG": {Name: "apac", ZoneIndex: 6, Remote: true},
}

// ZoneForRegion resolves the delivery zone for a region code.
func ZoneForRegion(region string) ShippingZone {
	normalized := strings.ToUpper(strings.TrimSpace(region))
	if zone, ok := shippingZoneMap[normalized]; ok {
		return zone
	}
	// Fall back on prefix matching so a new sub-region inherits its macro zone.
	for code, zone := range shippingZoneMap {
		if strings.HasPrefix(normalized, code) {
			return zone
		}
	}
	return ShippingZone{Name: "us-west", ZoneIndex: 2}
}

// ShippingEstimator computes delivery fees from weight, priority and zone.
type ShippingEstimator struct {
	BaseByPriority   map[string]int
	PerKgByPriority  map[string]int
	DaysByPriority   map[string]int
	FreeShippingOver int
	FuelSurchargeBps int
}

// DefaultShippingEstimator returns the estimator used by the platform bench.
func DefaultShippingEstimator() ShippingEstimator {
	return ShippingEstimator{
		BaseByPriority: map[string]int{
			"standard":  500,
			"express":   1200,
			"wholesale": 750,
		},
		PerKgByPriority: map[string]int{
			"standard":  80,
			"express":   210,
			"wholesale": 60,
		},
		DaysByPriority: map[string]int{
			"standard":  5,
			"express":   2,
			"wholesale": 7,
		},
		FreeShippingOver: 15000,
		FuelSurchargeBps: 350,
	}
}

// Estimate returns the shipping option for a cart and priority. Subtotal at or
// above FreeShippingOver waives the base fee on standard shipping; remote
// zones add one zone step of distance cost.
func (e ShippingEstimator) Estimate(cart Cart, priority, region string) ShippingOption {
	priority = strings.ToLower(strings.TrimSpace(priority))
	if priority == "" {
		priority = "standard"
	}
	base, ok := e.BaseByPriority[priority]
	if !ok {
		priority = "standard"
		base = e.BaseByPriority[priority]
	}
	perKg := e.PerKgByPriority[priority]
	days := e.DaysByPriority[priority]
	zone := ZoneForRegion(region)
	weightKg := cart.TotalWeightGrams() / 1000
	if cart.TotalWeightGrams()%1000 != 0 {
		weightKg++
	}
	if weightKg < 1 {
		weightKg = 1
	}
	subtotal := cart.Subtotal()
	freeOver := 0
	if priority == "standard" && subtotal >= e.FreeShippingOver {
		base = 0
		freeOver = e.FreeShippingOver
	}
	zoneSurcharge := zone.ZoneIndex * 75
	remote := 0
	if zone.Remote {
		remote = 400
	}
	weightCost := weightKg * perKg
	fuel := (base + weightCost + zoneSurcharge + remote) * e.FuelSurchargeBps / 10000
	total := base + weightCost + zoneSurcharge + remote + fuel
	if base == 0 && freeOver > 0 {
		// Free shipping waives the base but still bills handling and fuel.
		total = weightCost + zoneSurcharge + remote + (weightCost+zoneSurcharge+remote)*e.FuelSurchargeBps/10000
	}
	carrier := "meridian-ground"
	serviceLevel := "ground"
	if priority == "express" {
		carrier = "meridian-express"
		serviceLevel = "priority"
	}
	return ShippingOption{
		Code:             priority,
		Carrier:          carrier,
		ServiceLevel:     serviceLevel,
		BaseCents:        base,
		PerKgCents:       perKg,
		FuelSurchargeBps: e.FuelSurchargeBps,
		EstimatedDays:    days + zone.ZoneIndex,
		TotalCents:       total,
		FreeOverCents:    freeOver,
	}
}
