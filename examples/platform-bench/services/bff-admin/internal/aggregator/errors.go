package aggregator

import "errors"

var (
	// ErrNotFound is returned when a requested order does not exist.
	ErrNotFound = errors.New("order not found")
	errNoQuery  = errors.New("aggregator has no database query function")
	errEmptyOrderID = errors.New("order id is required")
)
