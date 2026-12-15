package events_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"meridian/services/svc-shipping/internal/events"
)

func TestDispatchedEventValidationAndRoundTrip(t *testing.T) {
	event := events.DispatchedEvent{
		ShipmentID: "shp-ord_1", OrderID: "ord_1", Carrier: "meridian-ground", TrackingCode: "TRK-ABCDEFGH",
	}
	if err := event.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	payload, err := event.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(payload), `"occurred_at"`) {
		t.Fatalf("payload = %s", payload)
	}
	decoded, err := events.DecodeDispatched(payload)
	if err != nil || decoded.ShipmentID != event.ShipmentID || decoded.OrderID != event.OrderID {
		t.Fatalf("Decode = %+v, %v", decoded, err)
	}
	invalid := events.DispatchedEvent{OrderID: "ord_1"}
	if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), "shipment_id") {
		t.Fatalf("invalid err = %v", err)
	}
	if _, err := invalid.Marshal(); err == nil {
		t.Fatal("invalid marshal should fail")
	}
	if _, err := events.DecodeDispatched([]byte("not json")); err == nil {
		t.Fatal("bad json should fail decode")
	}
	if _, err := events.DecodeDispatched([]byte(`{"order_id":"x"}`)); err == nil {
		t.Fatal("incomplete payload should fail decode")
	}
}

func TestMemoryPublisher(t *testing.T) {
	publisher := &events.MemoryPublisher{}
	event := events.DispatchedEvent{
		ShipmentID: "shp-ord_1", OrderID: "ord_1", Carrier: "meridian-ground", TrackingCode: "TRK-ABCDEFGH",
	}
	if err := publisher.PublishDispatched(context.Background(), event); err != nil {
		t.Fatalf("PublishDispatched: %v", err)
	}
	if len(publisher.Events) != 1 || publisher.Events[0].OrderID != "ord_1" {
		t.Fatalf("events = %+v", publisher.Events)
	}
	if err := publisher.PublishDispatched(context.Background(), events.DispatchedEvent{}); err == nil {
		t.Fatal("invalid event should fail")
	}
	publisher.Err = errors.New("boom")
	if err := publisher.PublishDispatched(context.Background(), event); err == nil {
		t.Fatal("injected error should surface")
	}
	publisher.Err = nil
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := publisher.PublishDispatched(cancelled, event); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled err = %v", err)
	}
}

func TestNATSPublisherFailsAgainstClosedPort(t *testing.T) {
	publisher := events.NewNATSPublisher("127.0.0.1", 1)
	event := events.DispatchedEvent{
		ShipmentID: "shp-x", OrderID: "ord-x", Carrier: "meridian-ground", TrackingCode: "TRK-ABCDEFGH",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2000000000)
	defer cancel()
	if err := publisher.PublishDispatched(ctx, event); err == nil {
		t.Fatal("expected connection failure")
	}
	if err := publisher.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
}
