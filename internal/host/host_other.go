//go:build !linux

package host

import (
	"errors"
	"time"
)

// Collector is a stub off Linux so the rest of the agent can be built and
// tested on a development machine.
type Collector struct{ disks []string }

func NewCollector(disks []string) *Collector { return &Collector{disks: disks} }

func (c *Collector) Collect() (Sample, error) {
	return Sample{Time: time.Now().UTC()}, errors.New("host metrics are only collected on Linux")
}
