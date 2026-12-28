// Package orders holds the order, offer and trip domain: types, state
// machines with legal transitions, the Store interface (Postgres in
// internal/orders/pgstore, in-memory here) and the customer-facing service.
package orders

import (
	"errors"
	"fmt"
	"time"

	"swiftdispatch/internal/geo"
)

type OrderStatus string

const (
	OrderSearching OrderStatus = "SEARCHING"
	OrderOffered   OrderStatus = "OFFERED"
	OrderAssigned  OrderStatus = "ASSIGNED"
	OrderExpired   OrderStatus = "EXPIRED"
	OrderCancelled OrderStatus = "CANCELLED"
)

type TripStatus string

const (
	TripAccepted  TripStatus = "ACCEPTED"
	TripArriving  TripStatus = "ARRIVING"
	TripArrived   TripStatus = "ARRIVED"
	TripPickedUp  TripStatus = "PICKED_UP"
	TripDelivered TripStatus = "DELIVERED"
	TripCancelled TripStatus = "CANCELLED"
)

type OfferStatus string

const (
	OfferPending  OfferStatus = "PENDING"
	OfferAccepted OfferStatus = "ACCEPTED"
	OfferDeclined OfferStatus = "DECLINED"
	OfferTimeout  OfferStatus = "TIMEOUT"
)

var (
	ErrNotFound          = errors.New("not found")
	ErrConflict          = errors.New("conflict: concurrent modification or stale state")
	ErrIllegalTransition = errors.New("illegal state transition")
	ErrQuoteExpired      = errors.New("quote expired or unknown")
	ErrInvalid           = errors.New("invalid request")
)

// Legal transitions. Anything not listed is rejected.
var orderTransitions = map[OrderStatus][]OrderStatus{
	OrderSearching: {OrderOffered, OrderExpired, OrderCancelled},
	OrderOffered:   {OrderSearching, OrderAssigned, OrderCancelled},
	OrderAssigned:  {OrderCancelled},
}

var tripTransitions = map[TripStatus][]TripStatus{
	TripAccepted: {TripArriving, TripCancelled},
	TripArriving: {TripArrived, TripCancelled},
	TripArrived:  {TripPickedUp, TripCancelled},
	TripPickedUp: {TripDelivered},
}

var offerTransitions = map[OfferStatus][]OfferStatus{
	OfferPending: {OfferAccepted, OfferDeclined, OfferTimeout},
}

func contains[T comparable](xs []T, x T) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func CanTransitionOrder(from, to OrderStatus) bool { return contains(orderTransitions[from], to) }
func CanTransitionTrip(from, to TripStatus) bool   { return contains(tripTransitions[from], to) }
func CanTransitionOffer(from, to OfferStatus) bool { return contains(offerTransitions[from], to) }

func illegal(kind string, from, to any) error {
	return fmt.Errorf("%w: %s %v -> %v", ErrIllegalTransition, kind, from, to)
}

// AllOrderStatuses etc. are used by exhaustive tests.
var (
	AllOrderStatuses = []OrderStatus{OrderSearching, OrderOffered, OrderAssigned, OrderExpired, OrderCancelled}
	AllTripStatuses  = []TripStatus{TripAccepted, TripArriving, TripArrived, TripPickedUp, TripDelivered, TripCancelled}
	AllOfferStatuses = []OfferStatus{OfferPending, OfferAccepted, OfferDeclined, OfferTimeout}
)

type Order struct {
	ID              string      `json:"id"`
	CustomerID      int64       `json:"customer_id"`
	VehicleType     string      `json:"vehicle_type"`
	Pickup          geo.Point   `json:"pickup"`
	Dropoff         geo.Point   `json:"dropoff"`
	PickupCell      string      `json:"pickup_cell"` // H3 res 8
	Status          OrderStatus `json:"status"`
	QuotedFarePaise int64       `json:"quoted_fare_paise"`
	SurgeMultiplier float64     `json:"surge_multiplier"`
	DistanceMeters  int         `json:"distance_m"`
	DurationSeconds int         `json:"duration_s"`
	CreatedAt       time.Time   `json:"created_at"`
	ExpiresAt       time.Time   `json:"expires_at"`
	Version         int         `json:"version"`
	ExcludedDrivers []int64     `json:"excluded_drivers,omitempty"`
}

func (o Order) Excludes(driverID int64) bool { return contains(o.ExcludedDrivers, driverID) }

type Offer struct {
	ID          string      `json:"id"`
	OrderID     string      `json:"order_id"`
	DriverID    int64       `json:"driver_id"`
	Status      OfferStatus `json:"status"`
	ETASeconds  int         `json:"eta_s"`
	CreatedAt   time.Time   `json:"created_at"`
	RespondedAt time.Time   `json:"responded_at,omitempty"`
}

type Trip struct {
	ID               string     `json:"id"`
	OrderID          string     `json:"order_id"`
	DriverID         int64      `json:"driver_id"`
	Status           TripStatus `json:"status"`
	PickupETASeconds int        `json:"pickup_eta_s"`
	AssignedAt       time.Time  `json:"assigned_at"`
	PickedUpAt       time.Time  `json:"picked_up_at,omitempty"`
	DeliveredAt      time.Time  `json:"delivered_at,omitempty"`
	Strategy         string     `json:"strategy"`
	Version          int        `json:"version"`
}

// AcceptParams carries what is needed to turn an accepted offer into a trip.
type AcceptParams struct {
	OfferID  string
	TripID   string
	Strategy string
	Now      time.Time
}
