package health

import (
	"errors"
	"math"
)

type Weights struct {
	Connections   float64 `json:"connections"`
	Performance   float64 `json:"performance"`
	Storage       float64 `json:"storage"`
	Replication   float64 `json:"replication"`
	Maintenance   float64 `json:"maintenance"`
	Horizon       float64 `json:"horizon"`
	WalCheckpoint float64 `json:"wal_checkpoint"`
	Locks         float64 `json:"locks"`
}

var ErrInvalidWeights = errors.New("invalid weights")

func DefaultWeights() Weights {
	return Weights{
		Connections:   weightConnections,
		Performance:   weightPerformance,
		Storage:       weightStorage,
		Replication:   weightReplication,
		Maintenance:   weightMaintenance,
		Horizon:       weightHorizon,
		WalCheckpoint: weightWalCheckpoint,
		Locks:         weightLocks,
	}
}

func (w Weights) Sum() float64 {
	return w.Connections + w.Performance + w.Storage + w.Replication + w.Maintenance +
		w.Horizon + w.WalCheckpoint + w.Locks
}

func (w Weights) Validate() error {
	values := [...]float64{
		w.Connections, w.Performance, w.Storage, w.Replication, w.Maintenance,
		w.Horizon, w.WalCheckpoint, w.Locks,
	}

	for _, v := range values {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return ErrInvalidWeights
		}
	}

	if w.Sum() <= 0 {
		return ErrInvalidWeights
	}

	return nil
}

func (w Weights) Normalize() Weights {
	sum := w.Sum()
	if sum <= 0 {
		return w
	}

	if math.Abs(sum-1.0) < 1e-9 {
		return w
	}

	return Weights{
		Connections:   w.Connections / sum,
		Performance:   w.Performance / sum,
		Storage:       w.Storage / sum,
		Replication:   w.Replication / sum,
		Maintenance:   w.Maintenance / sum,
		Horizon:       w.Horizon / sum,
		WalCheckpoint: w.WalCheckpoint / sum,
		Locks:         w.Locks / sum,
	}
}

func (w Weights) byCategory(name Category) float64 {
	switch name {
	case CategoryConnections:
		return w.Connections
	case CategoryPerformance:
		return w.Performance
	case CategoryStorage:
		return w.Storage
	case CategoryReplication:
		return w.Replication
	case CategoryMaintenance:
		return w.Maintenance
	case CategoryHorizon:
		return w.Horizon
	case CategoryWalCheckpoint:
		return w.WalCheckpoint
	case CategoryLocks:
		return w.Locks
	default:
		return 0
	}
}
