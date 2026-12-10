package tcpusb

// rollingCounter provides a rolling counter with min/max bounds.
type rollingCounter struct {
	max uint32
	min uint32
	now uint32
}

// newRollingCounter creates a new rolling counter.
func newRollingCounter(limit uint32) *rollingCounter {
	return &rollingCounter{
		max: limit,
		min: 1,
		now: 1,
	}
}

// Next returns the next value in the counter.
func (rc *rollingCounter) Next() uint32 {
	if rc.now >= rc.max {
		rc.now = rc.min
	} else {
		rc.now++
	}
	return rc.now
}
