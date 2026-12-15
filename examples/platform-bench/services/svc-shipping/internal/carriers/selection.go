package carriers

import (
	"errors"
	"sort"
	"strings"
	"time"
)

var utcNow = func() time.Time { return time.Now().UTC() }

// CarrierOption describes one carrier and service level with base pricing.
type CarrierOption struct {
	Carrier       string `json:"carrier"`
	ServiceLevel  string `json:"service_level"`
	Name          string `json:"name"`
	BaseCents     int    `json:"base_cents"`
	PerKgCents    int    `json:"per_kg_cents"`
	MaxKG         int    `json:"max_kg"`
	MaxZoneIndex  int    `json:"max_zone_index"`
	FuelBps       int    `json:"fuel_surcharge_bps"`
	SupportsExpress bool `json:"supports_express"`
	RemoteOK      bool   `json:"remote_ok"`
}

// SelectionRequest carries everything a carrier quote needs.
type SelectionRequest struct {
	OrderID     string
	Priority    string
	Region      string
	Package     PackageSpec
	DeclaredCents int
}

// Quote is a rated carrier option.
type Quote struct {
	Carrier       string `json:"carrier"`
	ServiceLevel  string `json:"service_level"`
	FeeCents      int    `json:"fee_cents"`
	TransitDays   int    `json:"transit_days"`
	PromisedDate  string `json:"promised_date,omitempty"`
	Score         float64 `json:"score"`
	Reason        string `json:"reason,omitempty"`
}

// CarrierSelector rates available options and selects the cheapest valid one
// respecting priority, weight limits and remote destinations.
type CarrierSelector struct {
	Options    []CarrierOption
	Zones      ZoneMatrix
	DimWeight  DimensionalWeightCalculator
	SLA        SLAEstimator
}

// DefaultCarrierSelector returns the two Meridian carrier services: ground
// and express, matching the contract fees of 500 and 1200 cents.
func DefaultCarrierSelector() CarrierSelector {
	return CarrierSelector{
		Options: []CarrierOption{
			{
				Carrier: "meridian-ground", ServiceLevel: "ground", Name: "Meridian Ground",
				BaseCents: 500, PerKgCents: 80, MaxKG: 30, MaxZoneIndex: 8,
				FuelBps: 0, SupportsExpress: false, RemoteOK: true,
			},
			{
				Carrier: "meridian-express", ServiceLevel: "priority", Name: "Meridian Express",
				BaseCents: 1200, PerKgCents: 210, MaxKG: 25, MaxZoneIndex: 7,
				FuelBps: 0, SupportsExpress: true, RemoteOK: true,
			},
			{
				Carrier: "partner-freight", ServiceLevel: "freight", Name: "Partner Freight",
				BaseCents: 650, PerKgCents: 60, MaxKG: 50, MaxZoneIndex: 3,
				FuelBps: 250, SupportsExpress: false, RemoteOK: false,
			},
		},
		Zones:     DefaultZoneMatrix(),
		DimWeight: DefaultDimensionalWeightCalculator(),
		SLA:       DefaultSLAEstimator(),
	}
}

// QuoteFor rates one carrier option for a request. The second return is false
// when the option cannot serve the destination, weight or service level.
func (s CarrierSelector) QuoteFor(option CarrierOption, req SelectionRequest) (Quote, bool) {
	zone := s.Zones.Lookup(req.Region)
	priority := strings.ToLower(strings.TrimSpace(req.Priority))
	if priority == "" {
		priority = "standard"
	}
	if priority == "express" && !option.SupportsExpress {
		return Quote{}, false
	}
	if zone.Index > option.MaxZoneIndex {
		return Quote{}, false
	}
	if zone.Remote && !option.RemoteOK {
		return Quote{}, false
	}
	billableKG := s.DimWeight.BillableKG(req.Package)
	if billableKG > option.MaxKG {
		return Quote{}, false
	}
	fee := option.BaseCents + billableKG*option.PerKgCents
	fee += zone.Index * 75
	if zone.RemoteSurcharge > 0 {
		fee += zone.RemoteSurcharge
	}
	fee += s.DimWeight.SurchargeCents(req.Package)
	if option.FuelBps > 0 {
		fee += fee * option.FuelBps / 10000
	}
	serviceLevel := option.ServiceLevel
	transitDays := s.SLA.EstimateDays(zone, serviceLevel)
	var promised string
	if req.DeclaredCents >= 0 {
		promised = s.SLA.PromisedDate(utcNow(), zone, serviceLevel).Format("2006-01-02")
	}
	score := float64(fee) + float64(transitDays)*100
	return Quote{
		Carrier: option.Carrier, ServiceLevel: serviceLevel, FeeCents: fee,
		TransitDays: transitDays, PromisedDate: promised, Score: score,
	}, true
}

// Select rates every matching option and returns the best one. Express
// priority narrows to express-capable carriers; standard considers all.
func (s CarrierSelector) Select(req SelectionRequest) (Quote, error) {
	if req.Package.ActualGrams == 0 {
		// Callers without a physical package still get contract-rate shipping
		// using a default small parcel envelope.
		req.Package = PackageSpec{LengthCM: 30, WidthCM: 20, HeightCM: 15, ActualGrams: 1200}
	}
	if err := req.Package.Validate(); err != nil {
		return Quote{}, err
	}
	var quotes []Quote
	for _, option := range s.Options {
		if quote, ok := s.QuoteFor(option, req); ok {
			quotes = append(quotes, quote)
		}
	}
	if len(quotes) == 0 {
		return Quote{}, errors.New("no carrier can serve this request")
	}
	sort.SliceStable(quotes, func(i, j int) bool {
		if quotes[i].Score == quotes[j].Score {
			return quotes[i].Carrier < quotes[j].Carrier
		}
		return quotes[i].Score < quotes[j].Score
	})
	best := quotes[0]
	if strings.EqualFold(strings.TrimSpace(req.Priority), "express") {
		for _, quote := range quotes {
			if quote.ServiceLevel == "priority" {
				best = quote
				break
			}
		}
	}
	return best, nil
}

// RateTable returns every valid quote for a request, used by the estimate
// endpoint to show alternatives.
func (s CarrierSelector) RateTable(req SelectionRequest) []Quote {
	if req.Package.ActualGrams == 0 {
		req.Package = PackageSpec{LengthCM: 30, WidthCM: 20, HeightCM: 15, ActualGrams: 1200}
	}
	var quotes []Quote
	for _, option := range s.Options {
		if quote, ok := s.QuoteFor(option, req); ok {
			quotes = append(quotes, quote)
		}
	}
	sort.SliceStable(quotes, func(i, j int) bool { return quotes[i].FeeCents < quotes[j].FeeCents })
	return quotes
}

// ResolveFee applies the historical contract fee schedule for dispatch when
// no carrier selector override is configured. Ground is 500 cents and express
// is 1200 cents, independent of dimensional weight.
func ResolveFee(priority string) (carrier string, feeCents int) {
	if strings.EqualFold(strings.TrimSpace(priority), "express") {
		return "meridian-express", 1200
	}
	return "meridian-ground", 500
}
