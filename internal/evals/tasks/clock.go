package tasks

import (
	"sync"
	"time"
)

// Sleep detection. On macOS the monotonic clock stops while the machine
// sleeps and the wall clock does not, so a wall-clock jump larger than the
// monotonic time that passed means the machine slept (or its clock was
// set). Such an attempt is neither model time nor a timeout: it is thrown
// away and run again.

// sleepSlack is how far the two clocks may drift apart before an attempt is
// discarded.
const sleepSlack = 5 * time.Second

// maxSleepRetries bounds the reruns of one attempt.
const maxSleepRetries = 3

// wallNow reads the wall clock without its monotonic reading. Tests replace it.
var (
	clockMu sync.Mutex
	wallNow = func() time.Time { return time.Now().Round(0) }
)

func readWall() time.Time {
	clockMu.Lock()
	defer clockMu.Unlock()
	return wallNow()
}

type span struct{ wall, mono time.Time }

func startSpan() span { return span{wall: readWall(), mono: time.Now()} }

// slept returns how much more wall time than monotonic time passed, when
// that is more than sleepSlack; otherwise 0.
func (s span) slept() time.Duration {
	gap := readWall().Sub(s.wall) - time.Since(s.mono)
	if gap > sleepSlack || gap < -sleepSlack {
		return gap
	}
	return 0
}
