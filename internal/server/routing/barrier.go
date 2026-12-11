//go:build !integration

package routing

import "time"

func integrationBarrier(string, int64, int64) {}

func integrationDrainTimeout(_ int64, fallback time.Duration) time.Duration { return fallback }
