package carriers

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ZoneMatrix maps destination region prefixes to shipping zones and transit
// bands. It is deliberately data-only so a new region is a table change, not a
// code path.
type ZoneMatrix struct {
	Zones map[string]Zone
}

// Zone describes one shipping zone's origin distance and remote surcharge.
type Zone struct {
	Name            string `json:"name"`
	Index           int    `json:"index"`
	Remote          bool   `json:"remote"`
	RemoteSurcharge int    `json:"remote_surcharge_cents"`
	TransitOffset   int    `json:"transit_offset_days"`
}

// DefaultZoneMatrix returns the Meridian warehouse zone table (origin
// us-west-1).
func DefaultZoneMatrix() ZoneMatrix {
	return ZoneMatrix{Zones: map[string]Zone{
		"US-CA": {Name: "us-west", Index: 1},
		"US-OR": {Name: "us-west", Index: 1},
		"US-WA": {Name: "us-west", Index: 1},
		"US-NV": {Name: "us-west", Index: 1},
		"US-NY": {Name: "us-east", Index: 3, TransitOffset: 1},
		"US-TX": {Name: "us-central", Index: 2, TransitOffset: 1},
		"US-FL": {Name: "us-east", Index: 3, TransitOffset: 1},
		"EU-DE": {Name: "eu-central", Index: 5, TransitOffset: 2, RemoteSurcharge: 250},
		"EU-FR": {Name: "eu-west", Index: 5, TransitOffset: 2, RemoteSurcharge: 250},
		"AP-SG": {Name: "apac", Index: 7, TransitOffset: 3, Remote: true, RemoteSurcharge: 600},
		"AP-JP": {Name: "apac", Index: 7, TransitOffset: 3, Remote: true, RemoteSurcharge: 600},
	}}
}

// Validate checks zone indices and names for consistency.
func (m ZoneMatrix) Validate() error {
	if len(m.Zones) == 0 {
		return errors.New("zone matrix is empty")
	}
	for code, zone := range m.Zones {
		if strings.TrimSpace(code) == "" {
			return errors.New("zone region code is empty")
		}
		if zone.Index < 1 || zone.Index > 10 {
			return fmt.Errorf("zone %s index %d out of range", code, zone.Index)
		}
		if strings.TrimSpace(zone.Name) == "" {
			return fmt.Errorf("zone %s has no name", code)
		}
		if zone.RemoteSurcharge < 0 {
			return fmt.Errorf("zone %s has negative surcharge", code)
		}
		if zone.TransitOffset < 0 || zone.TransitOffset > 14 {
			return fmt.Errorf("zone %s transit offset %d out of range", code, zone.TransitOffset)
		}
	}
	return nil
}

// Lookup resolves a region code by exact match then longest prefix, falling
// back to the domestic zone 2 default.
func (m ZoneMatrix) Lookup(region string) Zone {
	normalized := strings.ToUpper(strings.TrimSpace(region))
	if zone, ok := m.Zones[normalized]; ok {
		return zone
	}
	bestPrefix := ""
	var best Zone
	for code, zone := range m.Zones {
		if strings.HasPrefix(normalized, code) && len(code) > len(bestPrefix) {
			bestPrefix = code
			best = zone
		}
	}
	if bestPrefix != "" {
		return best
	}
	return Zone{Name: "us-default", Index: 2}
}

// RegionCodes returns the sorted region list.
func (m ZoneMatrix) RegionCodes() []string {
	codes := make([]string, 0, len(m.Zones))
	for code := range m.Zones {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	return codes
}

// ZoneCounts summarizes how many regions live in each named zone.
func (m ZoneMatrix) ZoneCounts() map[string]int {
	counts := map[string]int{}
	for _, zone := range m.Zones {
		counts[zone.Name]++
	}
	return counts
}

// IsDomestic reports whether a zone belongs to the domestic band (index <= 3).
func (z Zone) IsDomestic() bool {
	return z.Index <= 3
}
