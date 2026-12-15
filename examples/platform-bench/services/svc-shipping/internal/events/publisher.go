package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"meridian/services/go-shared/natswire"
)

// SubjectShipmentsDispatched is the NATS subject published for every new
// shipment.
const SubjectShipmentsDispatched = "meridian.shipments.dispatched"

// DispatchedEvent is the wire payload for meridian.shipments.dispatched.
type DispatchedEvent struct {
	ShipmentID   string `json:"shipment_id"`
	OrderID      string `json:"order_id"`
	Carrier      string `json:"carrier"`
	TrackingCode string `json:"tracking_code"`
	EventID      string `json:"event_id,omitempty"`
	OccurredAt   string `json:"occurred_at,omitempty"`
}

// Validate enforces the event's required fields before publishing.
func (e DispatchedEvent) Validate() error {
	switch {
	case e.ShipmentID == "":
		return errors.New("shipment_id is required")
	case e.OrderID == "":
		return errors.New("order_id is required")
	case e.Carrier == "":
		return errors.New("carrier is required")
	case e.TrackingCode == "":
		return errors.New("tracking_code is required")
	default:
		return nil
	}
}

// Marshal encodes the event as compact JSON, stamping occurrence time when
// absent.
func (e DispatchedEvent) Marshal() ([]byte, error) {
	if err := e.Validate(); err != nil {
		return nil, err
	}
	if e.OccurredAt == "" {
		e.OccurredAt = time.Now().UTC().Format(time.RFC3339)
	}
	return json.Marshal(e)
}

// Publisher sends shipment lifecycle events.
type Publisher interface {
	PublishDispatched(ctx context.Context, event DispatchedEvent) error
}

// NATSPublisher publishes events to a NATS endpoint using a persistent
// client for bursts and falling back to a direct publish on reconnect.
type NATSPublisher struct {
	Host   string
	Port   int
	Client *natswire.Client
}

// NewNATSPublisher constructs a publisher for host:port.
func NewNATSPublisher(host string, port int) *NATSPublisher {
	return &NATSPublisher{Host: host, Port: port}
}

// PublishDispatched sends the event payload to the shipments subject.
func (p *NATSPublisher) PublishDispatched(ctx context.Context, event DispatchedEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	payload, err := event.Marshal()
	if err != nil {
		return err
	}
	if p.Client == nil {
		client, err := natswire.Dial(p.Host, p.Port)
		if err != nil {
			return fmt.Errorf("nats connect failed: %w", err)
		}
		p.Client = client
	}
	if err := p.Client.Publish(SubjectShipmentsDispatched, payload); err != nil {
		// A stale persistent connection is dropped and retried once over a
		// fresh dial; publication is idempotent for consumers keyed by order.
		_ = p.Client.Close()
		p.Client = nil
		return natswire.Publish(p.Host, p.Port, SubjectShipmentsDispatched, payload)
	}
	return p.Client.Flush()
}

// Close closes the persistent client if present.
func (p *NATSPublisher) Close() error {
	if p.Client == nil {
		return nil
	}
	err := p.Client.Close()
	p.Client = nil
	return err
}

// MemoryPublisher records events for tests.
type MemoryPublisher struct {
	Events []DispatchedEvent
	Err    error
}

// PublishDispatched appends the event or returns the injected error.
func (m *MemoryPublisher) PublishDispatched(ctx context.Context, event DispatchedEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.Err != nil {
		return m.Err
	}
	if err := event.Validate(); err != nil {
		return err
	}
	m.Events = append(m.Events, event)
	return nil
}

// DecodeDispatched parses a published payload, used by consumers and tests.
func DecodeDispatched(payload []byte) (DispatchedEvent, error) {
	var event DispatchedEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return DispatchedEvent{}, err
	}
	if err := event.Validate(); err != nil {
		return DispatchedEvent{}, err
	}
	return event, nil
}
