package repository

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"meridian/services/go-shared/pgwire"
)

// Shipment is one dispatch record.
type Shipment struct {
	ID           string `json:"id"`
	OrderID      string `json:"order_id"`
	Carrier      string `json:"carrier"`
	TrackingCode string `json:"tracking_code"`
	FeeCents     int    `json:"fee_cents"`
	Status       string `json:"status"`
	CreatedAt    string `json:"created_at,omitempty"`
}

// ErrNotFound is returned when a shipment does not exist.
var ErrNotFound = errors.New("shipment not found")

// ErrInvalidTransition is returned when a label status change is not allowed.
var ErrInvalidTransition = errors.New("invalid shipment status transition")

// Repository is the persistence boundary for shipments.
type Repository interface {
	CreateIfAbsent(ctx context.Context, shipment Shipment) (Shipment, bool, error)
	GetByID(ctx context.Context, id string) (Shipment, error)
	GetByOrderID(ctx context.Context, orderID string) (Shipment, error)
	List(ctx context.Context, limit int) ([]Shipment, error)
	UpdateStatus(ctx context.Context, id, from, to string) (bool, error)
	Count(ctx context.Context) (int, error)
}

// PGRepository stores shipments in the platform Postgres database.
type PGRepository struct {
	Host     string
	Port     int
	User     string
	Database string
	Timeout  int
}

// NewPGRepository builds a Postgres-backed repository.
func NewPGRepository(host string, port int, database string) *PGRepository {
	return &PGRepository{Host: host, Port: port, User: "plat", Database: database, Timeout: 5}
}

func (r *PGRepository) query(sql string) ([]pgwire.Row, error) {
	port := r.Port
	if port <= 0 {
		port = 5432
	}
	return pgwire.Query(r.Host, port, r.User, r.Database, sql)
}

// CreateIfAbsent inserts a shipment unless one already exists for the order.
// The existing row wins for idempotent dispatch retries.
func (r *PGRepository) CreateIfAbsent(ctx context.Context, shipment Shipment) (Shipment, bool, error) {
	if err := ctx.Err(); err != nil {
		return Shipment{}, false, err
	}
	sql, err := pgwire.Insert("shipments", "id", "order_id", "carrier", "tracking_code", "fee_cents", "status").
		Values(shipment.ID, shipment.OrderID, shipment.Carrier, shipment.TrackingCode, shipment.FeeCents, shipment.Status).
		OnConflictDoNothing("order_id").
		Returning("id").
		Build()
	if err != nil {
		return Shipment{}, false, err
	}
	rows, err := r.query(sql)
	if err != nil {
		return Shipment{}, false, err
	}
	if len(rows) > 0 {
		created := shipment
		created.CreatedAt = "now()"
		return created, true, nil
	}
	existing, err := r.GetByOrderID(ctx, shipment.OrderID)
	if err != nil {
		return Shipment{}, false, err
	}
	return existing, false, nil
}

const shipmentColumns = "id, order_id, carrier, tracking_code, fee_cents, status, created_at"

func scanShipment(row pgwire.Row) Shipment {
	return Shipment{
		ID:           stringValue(row["id"]),
		OrderID:      stringValue(row["order_id"]),
		Carrier:      stringValue(row["carrier"]),
		TrackingCode: stringValue(row["tracking_code"]),
		FeeCents:     intValue(row["fee_cents"]),
		Status:       stringValue(row["status"]),
		CreatedAt:    stringValue(row["created_at"]),
	}
}

// GetByID fetches one shipment by primary key.
func (r *PGRepository) GetByID(ctx context.Context, id string) (Shipment, error) {
	if err := ctx.Err(); err != nil {
		return Shipment{}, err
	}
	rows, err := r.query(pgwire.Select("id", "order_id", "carrier", "tracking_code", "fee_cents", "status", "created_at").
		From("shipments").Where("id = ?", id).Limit(1).String())
	if err != nil {
		return Shipment{}, err
	}
	if len(rows) == 0 {
		return Shipment{}, ErrNotFound
	}
	return scanShipment(rows[0]), nil
}

// GetByOrderID fetches one shipment by its order id.
func (r *PGRepository) GetByOrderID(ctx context.Context, orderID string) (Shipment, error) {
	if err := ctx.Err(); err != nil {
		return Shipment{}, err
	}
	rows, err := r.query(pgwire.Select("id", "order_id", "carrier", "tracking_code", "fee_cents", "status", "created_at").
		From("shipments").Where("order_id = ?", orderID).Limit(1).String())
	if err != nil {
		return Shipment{}, err
	}
	if len(rows) == 0 {
		return Shipment{}, ErrNotFound
	}
	return scanShipment(rows[0]), nil
}

// List returns the newest shipments first.
func (r *PGRepository) List(ctx context.Context, limit int) ([]Shipment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := r.query(pgwire.Select("id", "order_id", "carrier", "tracking_code", "fee_cents", "status", "created_at").
		From("shipments").OrderBy("created_at DESC").Limit(limit).String())
	if err != nil {
		return nil, err
	}
	out := make([]Shipment, 0, len(rows))
	for _, row := range rows {
		out = append(out, scanShipment(row))
	}
	return out, nil
}

// ListRows returns raw string rows in the exact legacy JSON shape used by the
// /shipments endpoint.
func (r *PGRepository) ListRows(ctx context.Context, limit int) ([]map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := r.query("SELECT " + shipmentColumns + " FROM shipments ORDER BY created_at DESC LIMIT " + strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		item := map[string]any{}
		for key, value := range row {
			if value == nil {
				item[key] = nil
				continue
			}
			item[key] = *value
		}
		out = append(out, item)
	}
	return out, nil
}

// UpdateStatus performs a compare-and-set status transition.
func (r *PGRepository) UpdateStatus(ctx context.Context, id, from, to string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if strings.TrimSpace(id) == "" {
		return false, errors.New("shipment id is required")
	}
	rows, err := r.query(pgwire.Update("shipments").
		Set("status", to).
		Where("id = ? AND status = ?", id, from).
		Returning("id").String())
	if err != nil {
		return false, err
	}
	return len(rows) > 0, nil
}

// Count returns the total number of shipment rows.
func (r *PGRepository) Count(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	rows, err := r.query("SELECT count(*) AS n FROM shipments")
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return intValue(rows[0]["n"]), nil
}

// Ping verifies the database connection.
func (r *PGRepository) Ping(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	port := r.Port
	if port <= 0 {
		port = 5432
	}
	_, err := pgwire.Query(r.Host, port, r.User, r.Database, "SELECT 1")
	return err
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func intValue(value *string) int {
	if value == nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(*value))
	if err != nil {
		return 0
	}
	return n
}

// MemoryRepository is an in-memory Repository for unit tests and local dev.
type MemoryRepository struct {
	mu        sync.Mutex
	byID      map[string]Shipment
	byOrder   map[string]string
	order     []string
	createErr error
}

// NewMemoryRepository returns an empty store.
func NewMemoryRepository() *MemoryRepository {
	return &MemoryRepository{byID: map[string]Shipment{}, byOrder: map[string]string{}}
}

// SetCreateError injects a persistence failure for tests.
func (m *MemoryRepository) SetCreateError(err error) {
	m.mu.Lock()
	m.createErr = err
	m.mu.Unlock()
}

// CreateIfAbsent inserts a shipment when the order has none yet.
func (m *MemoryRepository) CreateIfAbsent(ctx context.Context, shipment Shipment) (Shipment, bool, error) {
	if err := ctx.Err(); err != nil {
		return Shipment{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.createErr != nil {
		return Shipment{}, false, m.createErr
	}
	if existingID, ok := m.byOrder[shipment.OrderID]; ok {
		return m.byID[existingID], false, nil
	}
	if shipment.CreatedAt == "" {
		shipment.CreatedAt = "2026-01-01T00:00:00Z"
	}
	m.byID[shipment.ID] = shipment
	m.byOrder[shipment.OrderID] = shipment.ID
	m.order = append(m.order, shipment.ID)
	return shipment, true, nil
}

// GetByID looks up a shipment by id.
func (m *MemoryRepository) GetByID(_ context.Context, id string) (Shipment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	shipment, ok := m.byID[id]
	if !ok {
		return Shipment{}, ErrNotFound
	}
	return shipment, nil
}

// GetByOrderID looks up a shipment by order.
func (m *MemoryRepository) GetByOrderID(_ context.Context, orderID string) (Shipment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.byOrder[orderID]
	if !ok {
		return Shipment{}, ErrNotFound
	}
	return m.byID[id], nil
}

// List returns shipments newest first (reverse insertion order).
func (m *MemoryRepository) List(_ context.Context, limit int) ([]Shipment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	out := make([]Shipment, 0, minInt(limit, len(m.order)))
	for i := len(m.order) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, m.byID[m.order[i]])
	}
	return out, nil
}

// UpdateStatus performs a compare-and-set transition in memory.
func (m *MemoryRepository) UpdateStatus(_ context.Context, id, from, to string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	shipment, ok := m.byID[id]
	if !ok || shipment.Status != from {
		return false, nil
	}
	shipment.Status = to
	m.byID[id] = shipment
	return true, nil
}

// Count returns the number of shipments.
func (m *MemoryRepository) Count(_ context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.byID), nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// DescribeSQL renders the insert statement used by CreateIfAbsent for
// diagnostics and SQL snapshot tests.
func DescribeSQL(shipment Shipment) string {
	return fmt.Sprintf(
		"INSERT INTO shipments (id, order_id, carrier, tracking_code, fee_cents, status) VALUES (%s, %s, %s, %s, %d, %s) ON CONFLICT (order_id) DO NOTHING RETURNING id",
		pgwire.Quote(shipment.ID), pgwire.Quote(shipment.OrderID), pgwire.Quote(shipment.Carrier),
		pgwire.Quote(shipment.TrackingCode), shipment.FeeCents, pgwire.Quote(shipment.Status),
	)
}
