package repository

import (
	"fmt"
	"strings"
	"time"
)

// Label statuses follow the carrier lifecycle.
const (
	StatusPending    = "pending"
	StatusDispatched = "dispatched"
	StatusInTransit  = "in_transit"
	StatusDelivered  = "delivered"
	StatusReturned   = "returned"
	StatusCancelled  = "cancelled"
)

var allowedTransitions = map[string]map[string]bool{
	StatusPending:    {StatusDispatched: true, StatusCancelled: true},
	StatusDispatched: {StatusInTransit: true, StatusDelivered: true, StatusReturned: true},
	StatusInTransit:  {StatusDelivered: true, StatusReturned: true},
	StatusDelivered:  {StatusReturned: true},
	StatusReturned:   {},
	StatusCancelled:  {},
}

// ValidStatus reports whether status is one of the known label states.
func ValidStatus(status string) bool {
	_, ok := allowedTransitions[status]
	return ok
}

// CanTransition reports whether from -> to is a legal label lifecycle move.
// Same-state updates are allowed so retried deliveries are idempotent.
func CanTransition(from, to string) bool {
	if from == to {
		return ValidStatus(from)
	}
	targets, ok := allowedTransitions[from]
	if !ok {
		return false
	}
	return targets[to]
}

// NextStatus validates a transition and returns the new status.
func NextStatus(from, to string) (string, error) {
	if !ValidStatus(to) {
		return "", fmt.Errorf("%w: unknown target status %q", ErrInvalidTransition, to)
	}
	if !CanTransition(from, to) {
		return "", fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, from, to)
	}
	return to, nil
}

// Label is a printable carrier label payload.
type Label struct {
	ShipmentID  string `json:"shipment_id"`
	OrderID     string `json:"order_id"`
	Carrier     string `json:"carrier"`
	Tracking    string `json:"tracking_code"`
	Destination string `json:"destination"`
	WeightGrams int    `json:"weight_grams"`
	PrintedAt   string `json:"printed_at"`
}

// Barcode renders the machine-readable label string. Fields are pipe-separated
// and uppercased so handheld scanners can parse fixed segments.
func (l Label) Barcode() string {
	return strings.Join([]string{
		"MER",
		strings.ToUpper(l.ShipmentID),
		strings.ToUpper(l.OrderID),
		strings.ToUpper(l.Carrier),
		strings.ToUpper(l.Tracking),
	}, "|")
}

// Validate checks the label contains the required identity fields.
func (l Label) Validate() error {
	missing := []string{}
	if strings.TrimSpace(l.ShipmentID) == "" {
		missing = append(missing, "shipment_id")
	}
	if strings.TrimSpace(l.OrderID) == "" {
		missing = append(missing, "order_id")
	}
	if strings.TrimSpace(l.Carrier) == "" {
		missing = append(missing, "carrier")
	}
	if strings.TrimSpace(l.Tracking) == "" {
		missing = append(missing, "tracking_code")
	}
	if len(missing) > 0 {
		return fmt.Errorf("label missing %s", strings.Join(missing, ", "))
	}
	if l.WeightGrams < 0 {
		return fmt.Errorf("label weight must not be negative")
	}
	return nil
}

// RenderText renders a fixed-width human-readable label for logs/diagnostics.
func (l Label) RenderText() string {
	lines := []string{
		"MERIDIAN SHIPPING LABEL",
		"shipment: " + l.ShipmentID,
		"order:    " + l.OrderID,
		"carrier:  " + l.Carrier,
		"track:    " + l.Tracking,
	}
	if l.Destination != "" {
		lines = append(lines, "dest:     "+l.Destination)
	}
	lines = append(lines, "barcode:  "+l.Barcode())
	return strings.Join(lines, "\n")
}

// NewLabel builds a label stamped at the current UTC time.
func NewLabel(shipment Shipment, destination string, weightGrams int) Label {
	return Label{
		ShipmentID: shipment.ID, OrderID: shipment.OrderID, Carrier: shipment.Carrier,
		Tracking: shipment.TrackingCode, Destination: destination, WeightGrams: weightGrams,
		PrintedAt: time.Now().UTC().Format(time.RFC3339),
	}
}
