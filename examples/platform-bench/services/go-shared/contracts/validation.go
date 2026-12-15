package contracts

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ValidationError collects field-level validation failures so handlers can
// return one structured response instead of failing on the first field.
type ValidationError struct {
	Fields map[string]string
}

func (e *ValidationError) Error() string {
	if len(e.Fields) == 0 {
		return "validation failed"
	}
	keys := make([]string, 0, len(e.Fields))
	for key := range e.Fields {
		keys = append(keys, key)
	}
	// Deterministic output: insertion sort is plenty for a handful of fields.
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+": "+e.Fields[key])
	}
	return strings.Join(parts, "; ")
}

// Field rules used by the schema validators.
type FieldSpec struct {
	Required bool
	Type     string // string | int | bool | number
	Min      *float64
	Max      *float64
	Enum     []string
	Pattern  *regexp.Regexp
}

var skuPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)

// SKUPattern is the accepted catalog SKU shape.
func SKUPattern() *regexp.Regexp { return skuPattern }

// ValidateFields checks a decoded JSON object against specs. Numeric JSON
// values arrive as float64 from encoding/json when untyped; callers may also
// supply ints and int64s from typed structs.
func ValidateFields(payload map[string]any, specs map[string]FieldSpec) error {
	failures := map[string]string{}
	for field, spec := range specs {
		raw, present := payload[field]
		if !present || raw == nil {
			if spec.Required {
				failures[field] = "is required"
			}
			continue
		}
		switch spec.Type {
		case "string":
			text, ok := raw.(string)
			if !ok {
				failures[field] = "must be a string"
				continue
			}
			text = strings.TrimSpace(text)
			if spec.Required && text == "" {
				failures[field] = "must not be empty"
				continue
			}
			if len(spec.Enum) > 0 && !containsString(spec.Enum, text) {
				failures[field] = "must be one of " + strings.Join(spec.Enum, ", ")
			}
			if spec.Pattern != nil && text != "" && !spec.Pattern.MatchString(text) {
				failures[field] = "has an invalid format"
			}
			if spec.Max != nil && float64(len(text)) > *spec.Max {
				failures[field] = fmt.Sprintf("must be at most %d characters", int(*spec.Max))
			}
			if spec.Min != nil && float64(len(text)) < *spec.Min {
				failures[field] = fmt.Sprintf("must be at least %d characters", int(*spec.Min))
			}
		case "int":
			if _, ok := intValue(raw); !ok {
				failures[field] = "must be an integer"
				continue
			}
			value, _ := floatValue(raw)
			if !within(value, spec.Min, spec.Max) {
				failures[field] = rangeMessage(spec)
			}
		case "number":
			value, ok := floatValue(raw)
			if !ok {
				failures[field] = "must be a number"
				continue
			}
			if !within(value, spec.Min, spec.Max) {
				failures[field] = rangeMessage(spec)
			}
		case "bool":
			if _, ok := raw.(bool); !ok {
				failures[field] = "must be a boolean"
			}
		}
	}
	if len(failures) > 0 {
		return &ValidationError{Fields: failures}
	}
	return nil
}

func containsString(list []string, needle string) bool {
	for _, item := range list {
		if item == needle {
			return true
		}
	}
	return false
}

func intValue(raw any) (int64, bool) {
	switch typed := raw.(type) {
	case int:
		return int64(typed), true
	case int64:
		return typed, true
	case float64:
		if typed != float64(int64(typed)) {
			return 0, false
		}
		return int64(typed), true
	default:
		return 0, false
	}
}

func floatValue(raw any) (float64, bool) {
	switch typed := raw.(type) {
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case float64:
		return typed, true
	default:
		return 0, false
	}
}

func within(value float64, min, max *float64) bool {
	if min != nil && value < *min {
		return false
	}
	if max != nil && value > *max {
		return false
	}
	return true
}

func rangeMessage(spec FieldSpec) string {
	if spec.Min != nil && spec.Max != nil {
		return fmt.Sprintf("must be between %g and %g", *spec.Min, *spec.Max)
	}
	if spec.Min != nil {
		return fmt.Sprintf("must be at least %g", *spec.Min)
	}
	if spec.Max != nil {
		return fmt.Sprintf("must be at most %g", *spec.Max)
	}
	return "is out of range"
}

func floatPtr(value float64) *float64 { return &value }

// QuoteRequest is the POST /quote wire request contract.
type QuoteRequest struct {
	SKU            string `json:"sku"`
	Qty            int    `json:"qty"`
	PromoCode      string `json:"promo_code"`
	Region         string `json:"region"`
	UnitPriceCents int    `json:"unit_price_cents"`
	Currency       string `json:"currency"`
}

// Validate quote input after defaults have been applied.
func (q QuoteRequest) Validate() error {
	if strings.TrimSpace(q.SKU) == "" && q.UnitPriceCents <= 0 {
		return errors.New("sku or unit_price_cents is required")
	}
	if q.Qty < 0 {
		return errors.New("qty must be positive")
	}
	if q.UnitPriceCents < 0 {
		return errors.New("unit_price_cents must not be negative")
	}
	if q.Region != "" && len(q.Region) > 16 {
		return errors.New("region is too long")
	}
	return nil
}

// PromoAllowlist mirrors the contract-supported promotional codes in the
// Go pricing service. It is the single Go-side list; validation logic lives in
// the pricing policy package.
var PromoAllowlist = []string{"", "PROMO_SAVE10"}

// SupportedPriority reports whether priority is one of the contract values.
func SupportedPriority(priority string) bool {
	for _, item := range OrderPriorities {
		if item == priority {
			return true
		}
	}
	return false
}

// ReserveRequest validates an inventory reservation payload.
type ReserveRequest struct {
	SKU     string `json:"sku"`
	Qty     int    `json:"qty"`
	OrderID string `json:"order_id"`
}

// Validate checks the reservation invariants.
func (r ReserveRequest) Validate() error {
	failures := map[string]string{}
	if strings.TrimSpace(r.SKU) == "" {
		failures["sku"] = "is required"
	} else if !skuPattern.MatchString(r.SKU) {
		failures["sku"] = "has an invalid format"
	}
	if r.Qty <= 0 {
		failures["qty"] = "must be positive"
	}
	if strings.TrimSpace(r.OrderID) == "" {
		failures["order_id"] = "is required"
	}
	if len(failures) > 0 {
		return &ValidationError{Fields: failures}
	}
	return nil
}

// PaymentAuthorization validates the payment authorization payload.
type PaymentAuthorization struct {
	OrderRef       string `json:"order_ref"`
	AmountCents    int    `json:"amount_cents"`
	Currency       string `json:"currency"`
	IdempotencyKey string `json:"idempotency_key"`
}

// Validate checks the payment payload invariants.
func (p PaymentAuthorization) Validate() error {
	failures := map[string]string{}
	if strings.TrimSpace(p.OrderRef) == "" {
		failures["order_ref"] = "is required"
	}
	if p.AmountCents <= 0 {
		failures["amount_cents"] = "must be positive"
	}
	if p.Currency == "" {
		failures["currency"] = "is required"
	}
	if strings.TrimSpace(p.IdempotencyKey) == "" {
		failures["idempotency_key"] = "is required"
	}
	if len(failures) > 0 {
		return &ValidationError{Fields: failures}
	}
	return nil
}

// DefaultsForQuote returns schema specs for generic JSON request validation.
func QuoteFieldSpecs() map[string]FieldSpec {
	return map[string]FieldSpec{
		"sku":              {Type: "string", Pattern: skuPattern},
		"qty":              {Type: "int", Min: floatPtr(0), Max: floatPtr(10000)},
		"promo_code":       {Type: "string"},
		"region":           {Type: "string", Max: floatPtr(16)},
		"unit_price_cents": {Type: "int", Min: floatPtr(0)},
	}
}
