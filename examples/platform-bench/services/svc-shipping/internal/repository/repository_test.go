package repository_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"meridian/services/svc-shipping/internal/repository"
)

func sampleShipment(orderID string) repository.Shipment {
	return repository.Shipment{
		ID: "shp-" + orderID, OrderID: orderID, Carrier: "meridian-ground",
		TrackingCode: "TRK-ABCDEFGH", FeeCents: 500, Status: repository.StatusDispatched,
	}
}

func TestMemoryRepositoryLifecycle(t *testing.T) {
	ctx := context.Background()
	repo := repository.NewMemoryRepository()
	created, isNew, err := repo.CreateIfAbsent(ctx, sampleShipment("ord_1"))
	if err != nil || !isNew || created.ID != "shp-ord_1" {
		t.Fatalf("created=%+v new=%v err=%v", created, isNew, err)
	}
	duplicate := sampleShipment("ord_1")
	duplicate.TrackingCode = "TRK-ZZZZZZZZ"
	existing, isNew, err := repo.CreateIfAbsent(ctx, duplicate)
	if err != nil || isNew || existing.TrackingCode != "TRK-ABCDEFGH" {
		t.Fatalf("duplicate=%+v new=%v err=%v", existing, isNew, err)
	}
	byID, err := repo.GetByID(ctx, "shp-ord_1")
	if err != nil || byID.OrderID != "ord_1" {
		t.Fatalf("GetByID = %+v, %v", byID, err)
	}
	byOrder, err := repo.GetByOrderID(ctx, "ord_1")
	if err != nil || byOrder.ID != "shp-ord_1" {
		t.Fatalf("GetByOrderID = %+v, %v", byOrder, err)
	}
	if _, err := repo.GetByID(ctx, "missing"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("missing id err = %v", err)
	}
	if _, _, err := repo.CreateIfAbsent(ctx, sampleShipment("ord_2")); err != nil {
		t.Fatal(err)
	}
	list, err := repo.List(ctx, 10)
	if err != nil || len(list) != 2 || list[0].OrderID != "ord_2" {
		t.Fatalf("List = %+v, %v", list, err)
	}
	updated, err := repo.UpdateStatus(ctx, "shp-ord_1", repository.StatusDispatched, repository.StatusInTransit)
	if err != nil || !updated {
		t.Fatalf("UpdateStatus = %v, %v", updated, err)
	}
	stale, err := repo.UpdateStatus(ctx, "shp-ord_1", repository.StatusDispatched, repository.StatusDelivered)
	if err != nil || stale {
		t.Fatalf("stale update = %v, %v", stale, err)
	}
	count, err := repo.Count(ctx)
	if err != nil || count != 2 {
		t.Fatalf("Count = %d, %v", count, err)
	}
	repo.SetCreateError(errors.New("db down"))
	if _, _, err := repo.CreateIfAbsent(ctx, sampleShipment("ord_3")); err == nil {
		t.Fatal("expected injected error")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := repo.CreateIfAbsent(cancelled, sampleShipment("ord_4")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx err = %v", err)
	}
}

func TestLabelStatusTransitions(t *testing.T) {
	if !repository.ValidStatus(repository.StatusPending) || repository.ValidStatus("teleported") {
		t.Fatal("ValidStatus mismatch")
	}
	if !repository.CanTransition(repository.StatusPending, repository.StatusDispatched) {
		t.Fatal("pending -> dispatched should be allowed")
	}
	if repository.CanTransition(repository.StatusDelivered, repository.StatusPending) {
		t.Fatal("delivered -> pending must be rejected")
	}
	if !repository.CanTransition(repository.StatusDispatched, repository.StatusDispatched) {
		t.Fatal("same-state transition should be idempotent")
	}
	if _, err := repository.NextStatus(repository.StatusPending, repository.StatusDelivered); !errors.Is(err, repository.ErrInvalidTransition) {
		t.Fatalf("NextStatus err = %v", err)
	}
	if next, err := repository.NextStatus(repository.StatusDispatched, repository.StatusInTransit); err != nil || next != repository.StatusInTransit {
		t.Fatalf("NextStatus = %q, %v", next, err)
	}
}

func TestLabelRendering(t *testing.T) {
	shipment := sampleShipment("ord_9")
	label := repository.NewLabel(shipment, "US-CA", 1200)
	if err := label.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if got := label.Barcode(); got != "MER|SHP-ORD_9|ORD_9|MERIDIAN-GROUND|TRK-ABCDEFGH" {
		t.Fatalf("Barcode = %q", got)
	}
	text := label.RenderText()
	if !strings.Contains(text, "MERIDIAN SHIPPING LABEL") || !strings.Contains(text, "dest:     US-CA") {
		t.Fatalf("RenderText = %q", text)
	}
	bad := repository.Label{ShipmentID: "shp", OrderID: "", WeightGrams: -1}
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "order_id") {
		t.Fatalf("bad label err = %v", err)
	}
}

func TestIdempotencyCache(t *testing.T) {
	now := time.Unix(0, 0)
	cache := repository.NewIdempotencyCache(time.Minute)
	cache.SetClock(func() time.Time { return now })
	if _, ok := cache.Get("ord_1"); ok {
		t.Fatal("empty cache should miss")
	}
	shipment := sampleShipment("ord_1")
	cache.Put("ord_1", shipment)
	got, ok := cache.Get("ord_1")
	if !ok || got.ID != shipment.ID {
		t.Fatalf("Get = %+v, %v", got, ok)
	}
	now = now.Add(2 * time.Minute)
	if _, ok := cache.Get("ord_1"); ok {
		t.Fatal("expired entry should miss")
	}
	cache.Put("ord_2", shipment)
	cache.Invalidate("ord_2")
	if _, ok := cache.Get("ord_2"); ok {
		t.Fatal("invalidated entry should miss")
	}
	cache.SetClock(nil)
	stats := cache.Stats()
	if stats["hits"].(int64) != 1 || stats["stored"].(int64) != 2 {
		t.Fatalf("stats = %v", stats)
	}
	cache.Put("", shipment)
}

func TestPGRepositoryQueryShapes(t *testing.T) {
	if got := repository.DescribeSQL(sampleShipment("ord_1")); !strings.Contains(got, "ON CONFLICT (order_id) DO NOTHING RETURNING id") {
		t.Fatalf("DescribeSQL = %q", got)
	}
	repo := repository.NewPGRepository("127.0.0.1", 1, "plat_test")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := repo.GetByID(ctx, "shp-1"); err == nil {
		t.Fatal("expected connection failure against closed port")
	}
	cancelled, cancel2 := context.WithCancel(ctx)
	cancel2()
	if _, err := repo.GetByID(cancelled, "shp-1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx err = %v", err)
	}
	if updated, err := repo.UpdateStatus(cancelled, "shp-1", "a", "b"); updated || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled UpdateStatus = %v, %v", updated, err)
	}
}
