package cluster

import (
	"context"
	"sort"
	"time"
)

// Balancing parameters (design §4).
var (
	RebalanceInterval  = 72 * time.Hour
	RebalanceThreshold = 1.3 // act when the busiest member exceeds 130% of the mean
	RebalanceMaxMoves  = 32
	MembershipSettle   = 5 * time.Minute // no join balancing during deployments
	beijing            = time.FixedZone("CST", 8*3600)
)

// BucketLoad is the cost of one bucket and whether it has running work.
type BucketLoad struct {
	Cost float64
	Busy bool
}

// planMoves assigns buckets away from overloaded members. owners maps bucket
// to current owner; members are the eligible full members. It returns
// bucket -> new owner, at most max moves, preferring idle buckets.
func planMoves(owners map[int]string, loads []BucketLoad, members []string, max int, threshold float64) map[int]string {
	if len(members) < 2 {
		return nil
	}
	load := map[string]float64{}
	count := map[string]int{}
	for _, m := range members {
		load[m] = 0
	}
	total := 0.0
	for b, o := range owners {
		if _, ok := load[o]; !ok {
			continue
		}
		c := 1.0 // every bucket counts a little, so empty buckets spread too
		if b < len(loads) {
			c += loads[b].Cost
		}
		load[o] += c
		count[o]++
		total += c
	}
	mean := total / float64(len(members))
	moves := map[int]string{}
	for len(moves) < max {
		sort.Slice(members, func(i, j int) bool {
			if load[members[i]] != load[members[j]] {
				return load[members[i]] > load[members[j]]
			}
			return members[i] < members[j]
		})
		hi, lo := members[0], members[len(members)-1]
		if load[hi] <= mean*threshold && load[lo] > 0 {
			break
		}
		// The largest idle bucket of hi that does not overshoot lo past the mean.
		best, bestCost := -1, 0.0
		for b, o := range owners {
			if o != hi || moves[b] != "" {
				continue
			}
			c := 1.0
			busy := false
			if b < len(loads) {
				c += loads[b].Cost
				busy = loads[b].Busy
			}
			if busy || load[lo]+c > mean*threshold {
				continue
			}
			if c > bestCost {
				best, bestCost = b, c
			}
		}
		if best < 0 {
			break
		}
		moves[best] = lo
		load[hi] -= bestCost
		load[lo] += bestCost
	}
	return moves
}

// dueScheduled reports whether a scheduled rebalance is due: the first
// leader refresh after 0:00 Beijing time once the interval has passed.
func dueScheduled(last, now time.Time) bool {
	if now.Sub(last) < RebalanceInterval-time.Hour {
		return false
	}
	local := now.In(beijing)
	return local.Hour() == 0
}

// rebalance runs on the leader in multi mode.
func (n *Node) rebalance(ctx context.Context, l Leader, buckets []Bucket, members []Member, full []string, now time.Time) {
	if l.Mode != ModeMulti || len(full) < 2 || n.cfg.BucketLoads == nil {
		return
	}
	// Wait until membership has settled (deployments add and remove members).
	newest := time.Time{}
	for _, m := range members {
		if m.Alive(now) && m.Started.After(newest) {
			newest = m.Started
		}
	}
	if now.Sub(newest) < MembershipSettle {
		return
	}
	owners := map[int]string{}
	idle := false
	alive := map[string]bool{}
	for _, m := range full {
		alive[m] = true
	}
	for _, b := range buckets {
		if b.Target != "" && b.Target != b.Owner && alive[b.Target] {
			return // a planned move is still in progress
		}
		owners[BucketOf(b.ID)] = b.Owner
	}
	counts := map[string]int{}
	for _, o := range owners {
		counts[o]++
	}
	// A member that joined (or all members right after switching to multi)
	// holds far fewer buckets than average: fill it up to about the mean.
	average := float64(len(owners)) / float64(len(full))
	for _, m := range full {
		if float64(counts[m]) < average/2 {
			idle = true
		}
	}
	scheduled := dueScheduled(l.Rebalanced, now)
	if !idle && !scheduled {
		return
	}
	loads, err := n.cfg.BucketLoads(ctx)
	if err != nil {
		n.log.Warn("bucket loads unavailable; rebalance skipped", "error", err)
		return
	}
	moves := planMoves(owners, loads, append([]string(nil), full...), RebalanceMaxMoves, RebalanceThreshold)
	moved := 0
	for b, target := range moves {
		ok, err := n.store.SetTarget(ctx, BucketID(b), target, l.Term)
		if err != nil {
			n.log.Warn("rebalance target failed", "bucket", BucketID(b), "error", err)
			continue
		}
		if ok {
			moved++
		}
	}
	if err := n.store.MarkRebalanced(ctx, n.cfg.ID, l.Term); err != nil {
		n.log.Warn("rebalance record failed", "error", err)
	}
	n.log.Info("rebalance planned", "reason", map[bool]string{true: "member_below_average", false: "scheduled"}[idle], "moves", moved, "members", len(full))
}
