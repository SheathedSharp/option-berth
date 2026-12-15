package aggregator

import (
	"context"
	"sort"
	"time"

)

// SLAThresholds maps order priority to the maximum allowed hours between
// order creation and dispatch (or from dispatch to delivery once shipped).
type SLAThresholds map[string]float64

// DefaultSLAThresholds matches the carrier service commitments.
func DefaultSLAThresholds() SLAThresholds {
	return SLAThresholds{
		"express":   24,
		"standard":  72,
		"wholesale": 120,
	}
}

// SLA constants for shipment transit windows once dispatched.
const (
	ShipmentExpressHours   = 48
	ShipmentStandardHours  = 120
	ShipmentWholesaleHours = 240
)

// SLABreach is one order or shipment that exceeded its commitment.
type SLABreach struct {
	OrderID    string  `json:"order_id"`
	ShipmentID string  `json:"shipment_id,omitempty"`
	Priority   string  `json:"priority"`
	Stage      string  `json:"stage"`
	AgeHours   float64 `json:"age_hours"`
	ThresholdHours float64 `json:"threshold_hours"`
	OverageHours float64 `json:"overage_hours"`
}

// SLAReport summarizes breaches at the time of evaluation.
type SLAReport struct {
	OK          bool        `json:"ok"`
	EvaluatedAt string      `json:"evaluated_at"`
	Checked     int         `json:"checked"`
	Breaches    []SLABreach `json:"breaches"`
}

const slaSQL = "SELECT o.id, o.priority, o.status, o.created_at, " +
	"s.id AS shipment_id, s.status AS shipment_status, s.created_at AS shipment_created_at " +
	"FROM orders o LEFT JOIN shipments s ON s.order_id = o.id " +
	"ORDER BY o.created_at DESC LIMIT 200"

// DetectSLABreaches scans recent orders and shipments for missed targets.
func (a *Aggregator) DetectSLABreaches(ctx context.Context) (SLAReport, error) {
	if a.Query == nil {
		return SLAReport{}, errNoQuery
	}
	rows, err := a.Query(slaSQL)
	if err != nil {
		return SLAReport{}, err
	}
	now := time.Now().UTC()
	if a.Now != nil {
		now = a.Now().UTC()
	}
	thresholds := DefaultSLAThresholds()
	report := SLAReport{OK: true, EvaluatedAt: now.Format(time.RFC3339), Breaches: []SLABreach{}}
	for _, row := range rows {
		report.Checked++
		priority := deref(row["priority"])
		if priority == "" {
			priority = "standard"
		}
		orderID := deref(row["id"])
		createdAt, err := parseTimestamp(deref(row["created_at"]))
		if err != nil {
			continue
		}
		shipmentID := deref(row["shipment_id"])
		shipmentStatus := deref(row["shipment_status"])
		if shipmentID != "" && shipmentStatus != "" && shipmentStatus != "pending" {
			// Dispatched: measure transit against the shipment window.
			shippedAt, err := parseTimestamp(deref(row["shipment_created_at"]))
			if err != nil {
				shippedAt = createdAt
			}
			threshold := transitThreshold(priority)
			age := hoursBetween(shippedAt, now)
			if shipmentStatus != "delivered" && age > threshold {
				report.Breaches = append(report.Breaches, SLABreach{
					OrderID: orderID, ShipmentID: shipmentID, Priority: priority,
					Stage: "transit", AgeHours: round1(age), ThresholdHours: threshold,
					OverageHours: round1(age - threshold),
				})
			}
			continue
		}
		threshold := thresholds[priority]
		if threshold <= 0 {
			threshold = thresholds["standard"]
		}
		age := hoursBetween(createdAt, now)
		if age > threshold {
			report.Breaches = append(report.Breaches, SLABreach{
				OrderID: orderID, Priority: priority, Stage: "dispatch",
				AgeHours: round1(age), ThresholdHours: threshold,
				OverageHours: round1(age - threshold),
			})
		}
	}
	sort.SliceStable(report.Breaches, func(i, j int) bool {
		return report.Breaches[i].OverageHours > report.Breaches[j].OverageHours
	})
	return report, nil
}

func transitThreshold(priority string) float64 {
	switch priority {
	case "express":
		return ShipmentExpressHours
	case "wholesale":
		return ShipmentWholesaleHours
	default:
		return ShipmentStandardHours
	}
}

func parseTimestamp(raw string) (time.Time, error) {
	layouts := []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999-07", "2006-01-02 15:04:05-07"}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed, nil
		}
	}
	return time.Parse("2006-01-02 15:04:05", raw)
}

func hoursBetween(from, to time.Time) float64 {
	return to.Sub(from).Hours()
}

func round1(value float64) float64 {
	return float64(int(value*10+0.5)) / 10
}

// SLAFit checks whether a single order row's age stays within threshold.
func SLAFit(priority string, ageHours float64) bool {
	threshold := DefaultSLAThresholds()[priority]
	if threshold <= 0 {
		threshold = DefaultSLAThresholds()["standard"]
	}
	return ageHours <= threshold
}

