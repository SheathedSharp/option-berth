package carriers

import "errors"

// PackageSpec is the physical envelope of a parcel in metric units.
type PackageSpec struct {
	LengthCM int `json:"length_cm"`
	WidthCM  int `json:"width_cm"`
	HeightCM int `json:"height_cm"`
	ActualGrams int `json:"actual_grams"`
}

// Validate rejects non-positive dimensions and unreasonable parcel sizes.
func (p PackageSpec) Validate() error {
	if p.LengthCM <= 0 || p.WidthCM <= 0 || p.HeightCM <= 0 {
		return errors.New("package dimensions must be positive")
	}
	if p.LengthCM > 300 || p.WidthCM > 300 || p.HeightCM > 300 {
		return errors.New("package dimensions exceed 300cm carrier limit")
	}
	if p.ActualGrams <= 0 {
		return errors.New("package weight must be positive")
	}
	if p.ActualGrams > 70_000 {
		return errors.New("package weight exceeds 70kg parcel limit")
	}
	return nil
}

// VolumeCM3 returns the cubic volume.
func (p PackageSpec) VolumeCM3() int {
	return p.LengthCM * p.WidthCM * p.HeightCM
}

// DimensionalWeightCalculator converts parcel volume to billed weight using a
// configurable volumetric divisor (5000 for metric parcel carriers).
type DimensionalWeightCalculator struct {
	Divisor       int
	MinBillableGrams int
	OversizeGirthCM int
}

// DefaultDimensionalWeightCalculator returns the Meridian parcel defaults.
func DefaultDimensionalWeightCalculator() DimensionalWeightCalculator {
	return DimensionalWeightCalculator{Divisor: 5000, MinBillableGrams: 500, OversizeGirthCM: 260}
}

// DimWeightGrams computes volumetric weight rounded up to the next gram.
// The divisor is expressed in cubic centimetres per kilogram (5000 for
// standard parcel carriers), so volume is converted to kilograms then grams.
func (c DimensionalWeightCalculator) DimWeightGrams(pkg PackageSpec) int {
	divisor := c.Divisor
	if divisor <= 0 {
		divisor = 5000
	}
	volume := pkg.VolumeCM3()
	return (volume*1000 + divisor - 1) / divisor
}

// BillableGrams picks the larger of actual and dimensional weight, never below
// the configured minimum.
func (c DimensionalWeightCalculator) BillableGrams(pkg PackageSpec) int {
	actual := pkg.ActualGrams
	dim := c.DimWeightGrams(pkg)
	billable := actual
	if dim > billable {
		billable = dim
	}
	if billable < c.MinBillableGrams {
		billable = c.MinBillableGrams
	}
	return billable
}

// BillableKG rounds billable grams up to whole kilograms for rate lookups.
func (c DimensionalWeightCalculator) BillableKG(pkg PackageSpec) int {
	grams := c.BillableGrams(pkg)
	return (grams + 999) / 1000
}

// GirthCM computes the longest side plus twice the sum of the other two sides.
func (c DimensionalWeightCalculator) GirthCM(pkg PackageSpec) int {
	sides := []int{pkg.LengthCM, pkg.WidthCM, pkg.HeightCM}
	// Sort three values ascending.
	if sides[0] > sides[1] {
		sides[0], sides[1] = sides[1], sides[0]
	}
	if sides[1] > sides[2] {
		sides[1], sides[2] = sides[2], sides[1]
	}
	if sides[0] > sides[1] {
		sides[0], sides[1] = sides[1], sides[0]
	}
	return sides[2] + 2*(sides[0]+sides[1])
}

// IsOversize reports whether the girth exceeds the configured carrier limit.
func (c DimensionalWeightCalculator) IsOversize(pkg PackageSpec) bool {
	limit := c.OversizeGirthCM
	if limit <= 0 {
		limit = 260
	}
	return c.GirthCM(pkg) > limit
}

// SurchargeCents returns the oversize handling surcharge for a package.
func (c DimensionalWeightCalculator) SurchargeCents(pkg PackageSpec) int {
	if !c.IsOversize(pkg) {
		return 0
	}
	return 1800
}

// Breakdown is a diagnostic view of the dimensional weight calculation.
type Breakdown struct {
	ActualGrams    int `json:"actual_grams"`
	DimensionalGrams int `json:"dimensional_grams"`
	BillableGrams  int `json:"billable_grams"`
	BillableKG     int `json:"billable_kg"`
	GirthCM        int `json:"girth_cm"`
	Oversize       bool `json:"oversize"`
	SurchargeCents int `json:"surcharge_cents"`
}

// Explain returns all intermediate values for a package.
func (c DimensionalWeightCalculator) Explain(pkg PackageSpec) Breakdown {
	return Breakdown{
		ActualGrams:      pkg.ActualGrams,
		DimensionalGrams: c.DimWeightGrams(pkg),
		BillableGrams:    c.BillableGrams(pkg),
		BillableKG:       c.BillableKG(pkg),
		GirthCM:          c.GirthCM(pkg),
		Oversize:         c.IsOversize(pkg),
		SurchargeCents:   c.SurchargeCents(pkg),
	}
}
