// Code generated from contracts/domain.json; DO NOT EDIT.

package contracts

const (
	ContractVersion = "v1"
	DefaultCurrency = "USD"
	TaxRateBps      = 825
	DefaultPriority = "standard"
)

var OrderPriorities = []string{
	"standard",
	"express",
	"wholesale",
}

const (
	SubjectOrdersCreated      = "meridian.orders.created"
	SubjectPaymentsAuthorized = "meridian.payments.authorized"
	SubjectShipmentsDispatched = "meridian.shipments.dispatched"
)
