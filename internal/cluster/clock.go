// Package cluster coordinates instances that share one MongoDB database and
// one shared data root: members, the leader (which also records the effective
// coordination mode), and the 256 write buckets.
//
// Every lease expiry is judged by the database clock: renewals store the
// database time ($currentDate) and takeovers compare against a database time
// read just before. The local clock is only used through Clock, whose offset
// to the database clock is measured on every heartbeat, to write lease times
// into documents that are replaced as a whole (repository documents).
package cluster

import (
	"sync/atomic"
	"time"
)

// Clock estimates the database clock from heartbeat round trips.
type Clock struct {
	offset atomic.Int64 // database minus local, nanoseconds
	known  atomic.Bool
}

func (c *Clock) Now() time.Time { return time.Now().Add(time.Duration(c.offset.Load())) }

// Offset reports the last measured database-minus-local difference.
func (c *Clock) Offset() (time.Duration, bool) {
	return time.Duration(c.offset.Load()), c.known.Load()
}

func (c *Clock) observe(database, sent, received time.Time) {
	middle := sent.Add(received.Sub(sent) / 2)
	c.offset.Store(int64(database.Sub(middle)))
	c.known.Store(true)
}
