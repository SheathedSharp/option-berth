package httpapi

import (
	"encoding/csv"
	"encoding/json"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

// CSVColumn defines one exported CSV field and how to render it.
type CSVColumn struct {
	Header string
	Value  func(row map[string]any) string
}

// OrderColumns is the stable column layout for order exports.
func OrderColumns() []CSVColumn {
	return []CSVColumn{
		{Header: "id", Value: func(row map[string]any) string { return stringField(row, "id") }},
		{Header: "sku", Value: func(row map[string]any) string { return stringField(row, "sku") }},
		{Header: "qty", Value: func(row map[string]any) string { return numberField(row, "qty") }},
		{Header: "total_cents", Value: func(row map[string]any) string { return numberField(row, "total_cents") }},
		{Header: "status", Value: func(row map[string]any) string { return stringField(row, "status") }},
		{Header: "priority", Value: func(row map[string]any) string { return stringField(row, "priority") }},
		{Header: "created_at", Value: func(row map[string]any) string { return stringField(row, "created_at") }},
		{Header: "shipment_id", Value: func(row map[string]any) string { return nestedField(row, "shipment", "id") }},
		{Header: "tracking_code", Value: func(row map[string]any) string { return nestedField(row, "shipment", "tracking_code") }},
		{Header: "receipt_shipment_id", Value: func(row map[string]any) string { return nestedField(row, "fulfillment_receipt", "shipment_id") }},
	}
}

// ShipmentColumns is the column layout for shipment exports.
func ShipmentColumns() []CSVColumn {
	return []CSVColumn{
		{Header: "id", Value: func(row map[string]any) string { return stringField(row, "id") }},
		{Header: "order_id", Value: func(row map[string]any) string { return stringField(row, "order_id") }},
		{Header: "carrier", Value: func(row map[string]any) string { return stringField(row, "carrier") }},
		{Header: "tracking_code", Value: func(row map[string]any) string { return stringField(row, "tracking_code") }},
		{Header: "status", Value: func(row map[string]any) string { return stringField(row, "status") }},
	}
}

// WriteCSV writes rows with the given column layout. Header is always emitted
// even when there are no rows so downstream spreadsheets keep their schema.
func WriteCSV(w io.Writer, columns []CSVColumn, rows []map[string]any) error {
	writer := csv.NewWriter(w)
	header := make([]string, len(columns))
	for i, column := range columns {
		header[i] = column.Header
	}
	if err := writer.Write(header); err != nil {
		return err
	}
	for _, row := range rows {
		record := make([]string, len(columns))
		for i, column := range columns {
			record[i] = sanitizeCSVCell(column.Value(row))
		}
		if err := writer.Write(record); err != nil {
			return err
		}
	}
	writer.Flush()
	return writer.Error()
}

// sanitizeCSVCell neutralizes spreadsheet formula prefixes while keeping the
// original value readable.
func sanitizeCSVCell(value string) string {
	if value == "" {
		return ""
	}
	switch value[0] {
	case '=', '+', '@':
		return "'" + value
	case '-':
		// Keep negative numbers intact; prefix only non-numeric strings.
		if _, err := strconv.ParseFloat(value, 64); err != nil {
			return "'" + value
		}
	}
	return value
}

func stringField(row map[string]any, key string) string {
	value, ok := row[key]
	if !ok || value == nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return typed
	default:
		return toString(typed)
	}
}

func numberField(row map[string]any, key string) string {
	value, ok := row[key]
	if !ok || value == nil {
		return ""
	}
	switch typed := value.(type) {
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case float64:
		if typed == float64(int64(typed)) {
			return strconv.FormatInt(int64(typed), 10)
		}
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case json.Number:
		return typed.String()
	default:
		return toString(typed)
	}
}

func nestedField(row map[string]any, parent, key string) string {
	nested, ok := row[parent].(map[string]any)
	if !ok {
		return ""
	}
	return stringField(nested, key)
}

func toString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case bool:
		if typed {
			return "true"
		}
		return "false"
	case json.Number:
		return typed.String()
	default:
		raw, err := json.Marshal(typed)
		if err != nil {
			return ""
		}
		return strings.Trim(string(raw), `"`)
	}
}

// ExportDocument is the JSON export envelope.
type ExportDocument struct {
	OK        bool             `json:"ok"`
	Resource  string           `json:"resource"`
	Format    string           `json:"format"`
	Count     int              `json:"count"`
	GeneratedAt string         `json:"generated_at"`
	Rows      []map[string]any `json:"rows"`
}

// BuildExportDocument wraps rows for JSON export with stable metadata.
func BuildExportDocument(resource string, rows []map[string]any, now time.Time) ExportDocument {
	if rows == nil {
		rows = []map[string]any{}
	}
	return ExportDocument{
		OK: true, Resource: resource, Format: "json", Count: len(rows),
		GeneratedAt: now.UTC().Format(time.RFC3339), Rows: rows,
	}
}

// SortRowsByKey returns a copy sorted by a string column, used before export
// so CSV output is deterministic across requests.
func SortRowsByKey(rows []map[string]any, key string) []map[string]any {
	copied := append([]map[string]any(nil), rows...)
	sort.SliceStable(copied, func(i, j int) bool {
		return stringField(copied[i], key) < stringField(copied[j], key)
	})
	return copied
}
