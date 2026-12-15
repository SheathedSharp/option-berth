package carriers_test

import (
	"testing"
	"time"

	"meridian/services/svc-shipping/internal/carriers"
)

func TestZoneMatrixLookupAndValidation(t *testing.T) {
	matrix := carriers.DefaultZoneMatrix()
	if err := matrix.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if zone := matrix.Lookup("us-ca"); zone.Name != "us-west" || zone.Index != 1 {
		t.Fatalf("zone = %+v", zone)
	}
	if zone := matrix.Lookup("US-CA-9"); zone.Name != "us-west" {
		t.Fatalf("prefix lookup = %+v", zone)
	}
	if zone := matrix.Lookup("ZZ-XX"); zone.Index != 2 {
		t.Fatalf("fallback zone = %+v", zone)
	}
	if zone := matrix.Lookup("AP-SG"); !zone.Remote || zone.IsDomestic() {
		t.Fatalf("remote zone = %+v", zone)
	}
	codes := matrix.RegionCodes()
	if len(codes) != 11 || codes[0] != "AP-JP" {
		t.Fatalf("codes = %v", codes)
	}
	counts := matrix.ZoneCounts()
	if counts["us-west"] != 4 {
		t.Fatalf("counts = %v", counts)
	}
	if err := (carriers.ZoneMatrix{}).Validate(); err == nil {
		t.Fatal("empty matrix should fail")
	}
	bad := carriers.ZoneMatrix{Zones: map[string]carriers.Zone{"US-CA": {Name: "x", Index: 99}}}
	if err := bad.Validate(); err == nil {
		t.Fatal("out of range zone index should fail")
	}
}

func TestDimensionalWeight(t *testing.T) {
	calc := carriers.DefaultDimensionalWeightCalculator()
	pkg := carriers.PackageSpec{LengthCM: 40, WidthCM: 30, HeightCM: 25, ActualGrams: 2500}
	if err := pkg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if pkg.VolumeCM3() != 30000 {
		t.Fatalf("volume = %d", pkg.VolumeCM3())
	}
	if got := calc.DimWeightGrams(pkg); got != 6000 {
		t.Fatalf("dim weight = %d", got)
	}
	if got := calc.BillableGrams(pkg); got != 6000 {
		t.Fatalf("billable = %d", got)
	}
	if got := calc.BillableKG(pkg); got != 6 {
		t.Fatalf("billable kg = %d", got)
	}
	light := carriers.PackageSpec{LengthCM: 60, WidthCM: 60, HeightCM: 60, ActualGrams: 1000}
	if got := calc.DimWeightGrams(light); got != 43200 {
		t.Fatalf("dim weight light = %d", got)
	}
	if got := calc.BillableGrams(light); got != 43200 {
		t.Fatalf("billable light = %d", got)
	}
	if got := calc.BillableGrams(carriers.PackageSpec{LengthCM: 10, WidthCM: 10, HeightCM: 10, ActualGrams: 100}); got != 500 {
		t.Fatalf("min billable = %d", got)
	}
	if got := calc.GirthCM(pkg); got != 150 {
		t.Fatalf("girth = %d", got)
	}
	big := carriers.PackageSpec{LengthCM: 120, WidthCM: 80, HeightCM: 60, ActualGrams: 5000}
	if !calc.IsOversize(big) || calc.SurchargeCents(big) != 1800 {
		t.Fatalf("oversize = %v surcharge=%d", calc.IsOversize(big), calc.SurchargeCents(big))
	}
	explain := calc.Explain(pkg)
	if explain.BillableKG != 6 || explain.Oversize {
		t.Fatalf("explain = %+v", explain)
	}
	if err := (carriers.PackageSpec{}).Validate(); err == nil {
		t.Fatal("empty package should fail")
	}
}

func TestSLAEstimatorBusinessDays(t *testing.T) {
	estimator := carriers.DefaultSLAEstimator()
	zone := carriers.Zone{Name: "us-west", Index: 1}
	// Monday 10:00 -> ground = 2+1 = 3 business days -> Thursday.
	monday := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	promised := estimator.PromisedDate(monday, zone, "ground")
	if promised.Weekday() != time.Thursday || promised.Format("2006-01-02") != "2026-03-05" {
		t.Fatalf("promised = %v", promised)
	}
	// Friday 16:00 (after cutoff) -> start Monday, express 1 day -> Tuesday.
	friday := time.Date(2026, 3, 6, 16, 0, 0, 0, time.UTC)
	promised = estimator.PromisedDate(friday, zone, "express")
	if promised.Format("2006-01-02") != "2026-03-10" {
		t.Fatalf("weekend promised = %v", promised)
	}
	remote := carriers.Zone{Name: "apac", Index: 7, Remote: true, TransitOffset: 3}
	if days := estimator.EstimateDays(remote, "ground"); days != 2+7+3 {
		t.Fatalf("remote ground days = %d", days)
	}
	if days := estimator.EstimateDays(remote, "express"); days != 3 {
		t.Fatalf("remote express days = %d", days)
	}
	if window := estimator.Window(zone, "express"); window != "1 business day" {
		t.Fatalf("window = %q", window)
	}
	if window := estimator.Window(remote, "ground"); window != "12 business days" {
		t.Fatalf("remote window = %q", window)
	}
	holiday := carriers.SLAEstimator{CutoffHour: 15, Holidays: map[string]bool{"2026-03-05": true}}
	if got := holiday.PromisedDate(monday, zone, "ground"); got.Format("2006-01-02") != "2026-03-06" {
		t.Fatalf("holiday promised = %v", got)
	}
}

func TestCarrierSelection(t *testing.T) {
	selector := carriers.DefaultCarrierSelector()
	req := carriers.SelectionRequest{
		OrderID: "ord_1", Priority: "standard", Region: "US-CA", DeclaredCents: 12900,
		Package: carriers.PackageSpec{LengthCM: 30, WidthCM: 20, HeightCM: 15, ActualGrams: 1200},
	}
	selected, err := selector.Select(req)
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if selected.Carrier != "meridian-ground" {
		t.Fatalf("selected = %+v", selected)
	}
	// 500 base + 2kg*80 + zone 1*75 = 735.
	if selected.FeeCents != 735 {
		t.Fatalf("fee = %d", selected.FeeCents)
	}
	expressReq := req
	expressReq.Priority = "express"
	express, err := selector.Select(expressReq)
	if err != nil || express.Carrier != "meridian-express" {
		t.Fatalf("express = %+v, %v", express, err)
	}
	heavyReq := req
	heavyReq.Package.ActualGrams = 60000
	if _, err := selector.Select(heavyReq); err == nil {
		t.Fatal("40kg parcel should have no eligible carrier")
	}
	emptyReq := carriers.SelectionRequest{Priority: "standard", Region: "US-CA"}
	emptySelected, err := selector.Select(emptyReq)
	if err != nil || emptySelected.Carrier == "" {
		t.Fatalf("default package = %+v, %v", emptySelected, err)
	}
	quotes := selector.RateTable(req)
	if len(quotes) < 2 {
		t.Fatalf("quotes = %+v", quotes)
	}
	if carrier, fee := carriers.ResolveFee("express"); carrier != "meridian-express" || fee != 1200 {
		t.Fatalf("ResolveFee express = %s %d", carrier, fee)
	}
	if carrier, fee := carriers.ResolveFee(""); carrier != "meridian-ground" || fee != 500 {
		t.Fatalf("ResolveFee standard = %s %d", carrier, fee)
	}
}

func TestTrackingGeneratorAndValidation(t *testing.T) {
	generator := carriers.DefaultTrackingGenerator()
	code, err := generator.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := carriers.ValidateTrackingCode(code); err != nil {
		t.Fatalf("ValidateTrackingCode(%q): %v", code, err)
	}
	if err := carriers.ValidateTrackingCode("TRK-AAAAAAAB"); err == nil {
		t.Fatal("bad check digit should fail validation")
	}
	if err := carriers.ValidateTrackingCode("BAD-12345678"); err == nil {
		t.Fatal("bad prefix should fail validation")
	}
	if err := carriers.ValidateTrackingCode("TRK-SHORT"); err == nil {
		t.Fatal("short code should fail validation")
	}
	if err := carriers.ValidateTrackingCode(""); err == nil {
		t.Fatal("empty code should fail validation")
	}
	if got := carriers.LegacyRandomAlpha(8); len(got) != 8 {
		t.Fatalf("LegacyRandomAlpha = %q", got)
	}
	if carriers.LegacyRandomAlpha(0) != "" {
		t.Fatal("zero length should return empty string")
	}
}
