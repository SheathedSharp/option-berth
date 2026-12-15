package contracts_test

import (
	"errors"
	"strings"
	"testing"

	"meridian/services/go-shared/contracts"
)

func TestMoneyAddAndCurrencyGuard(t *testing.T) {
	a := contracts.NewMoney(1250, "USD")
	b := contracts.NewMoney(750, "usd")
	sum, err := a.Add(b)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if sum.Amount != 2000 || sum.Currency != "USD" {
		t.Fatalf("sum = %+v", sum)
	}
	if _, err := a.Add(contracts.NewMoney(10, "EUR")); !errors.Is(err, contracts.ErrCurrencyMismatch) {
		t.Fatalf("expected currency mismatch, got %v", err)
	}
	if diff, err := sum.Sub(a); err != nil || diff.Amount != 750 {
		t.Fatalf("Sub = %+v, %v", diff, err)
	}
}

func TestMoneyPercentBasisPoints(t *testing.T) {
	if got := contracts.AmountTimesBpsFloor(2000, 825); got != 165 {
		t.Fatalf("floor tax = %d", got)
	}
	if got := contracts.AmountTimesBpsFloor(1800, 825); got != 148 {
		t.Fatalf("floor tax = %d", got)
	}
	if got := contracts.AmountTimesBpsRoundHalfUp(1800, 825); got != 149 {
		t.Fatalf("round tax = %d", got)
	}
	if got := contracts.AmountTimesBpsRoundHalfUp(-1800, 825); got != -149 {
		t.Fatalf("negative round tax = %d", got)
	}
	if got := contracts.NewMoney(25800, "USD").PercentBpsFloor(1500); got.Amount != 3870 {
		t.Fatalf("vip discount = %d", got.Amount)
	}
}

func TestFormatAndParseCents(t *testing.T) {
	cases := map[string]int64{
		"0":      0,
		"129.50": 12950,
		"1.5":    150,
		"-4.05":  -405,
		"12":     1200,
	}
	for input, want := range cases {
		got, err := contracts.ParseCents(input)
		if err != nil || got != want {
			t.Fatalf("ParseCents(%q) = %d, %v; want %d", input, got, err, want)
		}
	}
	if got := contracts.FormatCents(12950); got != "129.50" {
		t.Fatalf("FormatCents = %q", got)
	}
	if got := contracts.FormatCents(-405); got != "-4.05" {
		t.Fatalf("FormatCents negative = %q", got)
	}
	for _, bad := range []string{"", "1.234", "abc", "1..2", "1.2.3"} {
		if _, err := contracts.ParseCents(bad); err == nil {
			t.Fatalf("ParseCents(%q) should fail", bad)
		}
	}
}

func TestAllocatePreservesTotal(t *testing.T) {
	parts := contracts.Allocate(1000, []int64{1, 1, 1})
	var sum int64
	for _, part := range parts {
		sum += part
	}
	if sum != 1000 {
		t.Fatalf("Allocate sum = %d (%v)", sum, parts)
	}
	if parts[0] != 334 || parts[1] != 333 || parts[2] != 333 {
		t.Fatalf("Allocate = %v", parts)
	}
	weighted := contracts.Allocate(2000, []int64{1, 0, 3})
	if weighted[1] != 0 || weighted[0]+weighted[2] != 2000 {
		t.Fatalf("Allocate weighted = %v", weighted)
	}
	if got := contracts.Allocate(100, nil); got != nil {
		t.Fatalf("Allocate empty = %v", got)
	}
	if got := contracts.Allocate(100, []int64{0, 0}); got[0] != 0 || got[1] != 0 {
		t.Fatalf("Allocate zero weights = %v", got)
	}
}

func TestConvertCurrency(t *testing.T) {
	got, err := contracts.ConvertCurrency(1000, 0.92)
	if err != nil || got != 920 {
		t.Fatalf("ConvertCurrency = %d, %v", got, err)
	}
	if _, err := contracts.ConvertCurrency(1000, 0); err == nil {
		t.Fatal("expected invalid rate error")
	}
	rounded, _ := contracts.ConvertCurrency(333, 0.79)
	if rounded != 263 {
		t.Fatalf("rounded = %d", rounded)
	}
}

func TestValidationErrorIsDeterministic(t *testing.T) {
	req := contracts.ReserveRequest{SKU: "INVALID SKU", Qty: 0}
	err := req.Validate()
	var verr *contracts.ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("expected ValidationError, got %v", err)
	}
	message := verr.Error()
	if !strings.Contains(message, "order_id: is required") {
		t.Fatalf("message = %q", message)
	}
	if strings.Index(message, "order_id") > strings.Index(message, "qty") {
		t.Fatalf("fields not sorted: %q", message)
	}
	if err := (contracts.ReserveRequest{SKU: "sku-keyboard", Qty: 2, OrderID: "ord_1"}).Validate(); err != nil {
		t.Fatalf("valid reserve request failed: %v", err)
	}
}

func TestValidateFields(t *testing.T) {
	payload := map[string]any{
		"sku":  "sku-keyboard",
		"qty":  float64(2),
		"region": "US-CA",
	}
	if err := contracts.ValidateFields(payload, contracts.QuoteFieldSpecs()); err != nil {
		t.Fatalf("valid payload rejected: %v", err)
	}
	payload["qty"] = 1.5
	payload["region"] = "USA-CALIFORNIA-LONG"
	err := contracts.ValidateFields(payload, contracts.QuoteFieldSpecs())
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "qty") || !strings.Contains(err.Error(), "region") {
		t.Fatalf("error = %q", err)
	}
}

func TestPaymentAndPriorityValidation(t *testing.T) {
	if err := (contracts.PaymentAuthorization{
		OrderRef: "ord_1", AmountCents: 100, Currency: "USD", IdempotencyKey: "k",
	}).Validate(); err != nil {
		t.Fatalf("valid payment rejected: %v", err)
	}
	if err := (contracts.PaymentAuthorization{OrderRef: "", AmountCents: 0}).Validate(); err == nil {
		t.Fatal("empty payment should fail")
	}
	for _, priority := range contracts.OrderPriorities {
		if !contracts.SupportedPriority(priority) {
			t.Fatalf("priority %q not supported", priority)
		}
	}
	if contracts.SupportedPriority("teleport") {
		t.Fatal("unknown priority accepted")
	}
}
