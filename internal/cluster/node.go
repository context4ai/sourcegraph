package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
)

// Timing is variable only so tests can run the protocol quickly.
var (
	RenewInterval   = 10 * time.Second
	RefreshInterval = 5 * time.Second
	tickInterval    = time.Second
	// SelfStop: without a confirmed renewal for this long, stop all writes.
	SelfStop = 15 * time.Second
	// HandoffPatience: a planned handover waits this long for running work
	// before cancelling it.
	HandoffPatience = 10 * time.Minute
	// MemberRetention keeps expired member records briefly for diagnosis
	// (each process start is a member; the log files keep the history).
	MemberRetention = 10 * time.Minute
)

// Workload is the write side of the service as seen by the coordinator.
type Workload interface {
	// Drain stops new write work in the buckets and cancels running work when
	// force is set; it returns the buckets that have no write work left.
	Drain(buckets []int, force bool) []int
	// StopWrites cancels all write work at once (self-stop).
	StopWrites()
}

// Config identifies this instance.
type Config struct {
	ID       string // <pod>/<start id>, unique per process start
	Pod      string
	Address  string // host address used by other instances to forward
	Canary   bool   // small-traffic instance: reader only, never leader
	Desired  string // desired mode from the environment
	Revision string
	Logger   *slog.Logger
	// MemberGone is called by the leader for long-expired members (their
	// per-instance scratch can be removed).
	MemberGone func(Member)
	// BucketLoads reports each bucket's cost for balancing (leader, multi mode).
	BucketLoads func(context.Context) ([]BucketLoad, error)
}

// Node runs the coordination loop of one instance.
type Node struct {
	cfg   Config
	store *Store
	work  Workload
	log   *slog.Logger
	Clock Clock

	mu        sync.RWMutex
	owned     map[int]int64     // bucket -> owner epoch held by me
	draining  map[int]time.Time // planned handovers in progress
	leader    Leader
	isLeader  bool
	members   []Member
	buckets   []Bucket
	refreshed time.Time

	heavy      chan struct{} // one heavy Git operation per instance
	lastValid  atomic.Int64  // unix nanos of the start of the last confirmed renewal
	valid      atomic.Bool
	stopping   atomic.Bool
	lastRenew  time.Time
	lastSweep  time.Time
	stopLogged bool
}

func NewNode(cfg Config, store *Store, work Workload) *Node {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Node{cfg: cfg, store: store, work: work, log: cfg.Logger.With("component", "cluster", "instance", cfg.ID), owned: map[int]int64{}, draining: map[int]time.Time{}, heavy: make(chan struct{}, 1)}
}

func (n *Node) ID() string { return n.cfg.ID }

// Now is the database clock estimate.
func (n *Node) Now() time.Time { return n.Clock.Now() }

// CanWrite reports whether this instance may start or continue write work
// for a repository right now.
func (n *Node) CanWrite(repoID string) bool {
	b := BucketOf(repoID)
	if b < 0 || !n.valid.Load() || n.stopping.Load() {
		return false
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	_, mine := n.owned[b]
	_, leaving := n.draining[b]
	return mine && !leaving
}

// Valid reports whether the last confirmed renewal is recent (no self-stop).
func (n *Node) Valid() bool { return n.valid.Load() && !n.stopping.Load() }

// Status is a snapshot for diagnostics.
type Status struct {
	ID          string   `json:"instance"`
	Valid       bool     `json:"valid"`
	Stopping    bool     `json:"stopping"`
	Leader      string   `json:"leader"`
	LeaderTerm  int64    `json:"leader_term"`
	IsLeader    bool     `json:"is_leader"`
	Mode        string   `json:"mode"`
	ModeEpoch   int64    `json:"mode_epoch"`
	SingleOwner string   `json:"single_owner"`
	Owned       int      `json:"owned_buckets"`
	Draining    int      `json:"draining_buckets"`
	Members     []Member `json:"members"`
	ClockOffset string   `json:"db_clock_offset"`
	// BucketOwners maps bucket ("00".."ff") to its owner instance.
	BucketOwners map[string]string `json:"bucket_owners"`
}

func (n *Node) Status() Status {
	n.mu.RLock()
	defer n.mu.RUnlock()
	off, _ := n.Clock.Offset()
	owners := map[string]string{}
	for _, b := range n.buckets {
		if b.Owner != "" && !b.Released {
			owners[b.ID] = b.Owner
		}
	}
	return Status{BucketOwners: owners, ID: n.cfg.ID, Valid: n.valid.Load(), Stopping: n.stopping.Load(), Leader: n.leader.Owner, LeaderTerm: n.leader.Term, IsLeader: n.isLeader, Mode: n.leader.Mode, ModeEpoch: n.leader.ModeEpoch, SingleOwner: n.leader.SingleOwner, Owned: len(n.owned), Draining: len(n.draining), Members: append([]Member(nil), n.members...), ClockOffset: off.String()}
}

// Owners returns the latest bucket projection (for routing).
func (n *Node) Buckets() []Bucket {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return append([]Bucket(nil), n.buckets...)
}

// Run blocks until ctx ends. Call Shutdown first for a graceful handover.
func (n *Node) Run(ctx context.Context) {
	if err := n.init(ctx); err != nil {
		n.log.Error("cluster init failed; retrying", "error", err)
	}
	tick := time.NewTicker(tickInterval)
	defer tick.Stop()
	n.step(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			n.step(ctx)
		}
	}
}

func (n *Node) init(ctx context.Context) error {
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := n.store.EnsureBuckets(c); err != nil {
		return err
	}
	if err := n.store.EnsureHeavySlots(c); err != nil {
		return err
	}
	return n.store.InitLeader(c, n.cfg.Desired)
}

func (n *Node) step(ctx context.Context) {
	now := time.Now()
	if n.lastRenew.IsZero() || now.Sub(n.lastRenew) >= RenewInterval {
		n.lastRenew = now
		n.renew(ctx)
	}
	n.checkSelfStop()
	if now.Sub(n.refreshed) >= RefreshInterval {
		n.refreshed = now
		n.refresh(ctx)
	}
}

func (n *Node) memberRecord() Member {
	n.mu.RLock()
	owned := len(n.owned)
	n.mu.RUnlock()
	return Member{ID: n.cfg.ID, Pod: n.cfg.Pod, Address: n.cfg.Address, Canary: n.cfg.Canary, Desired: n.cfg.Desired, Protocol: Protocol, Revision: n.cfg.Revision, Started: startedAt, Draining: n.stopping.Load(), Buckets: owned}
}

var startedAt = time.Now().UTC()

// renew confirms membership and bucket ownership. Validity is measured from
// the start of the attempt (monotonic clock).
func (n *Node) renew(ctx context.Context) {
	start := time.Now()
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	sent := time.Now()
	dbNow, err := n.store.Heartbeat(c, n.memberRecord())
	received := time.Now()
	if err != nil {
		n.log.Warn("member heartbeat failed", "error", err)
		return
	}
	n.Clock.observe(dbNow, sent, received)
	n.mu.RLock()
	expected := len(n.owned)
	n.mu.RUnlock()
	if err := n.store.RenewHeavySlots(c, n.cfg.ID); err != nil {
		n.log.Warn("heavy git slot renewal failed", "error", err)
	}
	matched, err := n.store.RenewBuckets(c, n.cfg.ID)
	if err != nil {
		n.log.Warn("bucket renewal failed", "error", err)
		return
	}
	if int(matched) != expected && n.stopping.Load() {
		// Shutdown is releasing buckets concurrently; the count is expected to
		// drift and the handover keeps ownership consistent.
		return
	}
	if int(matched) != expected {
		// Some bucket is no longer mine: stop everything, then keep only what
		// the database confirms.
		n.log.Warn("bucket renewal count mismatch; stopping writes and reloading ownership", "expected", expected, "matched", matched)
		n.valid.Store(false)
		n.work.StopWrites()
		if err = n.reloadOwned(c); err != nil {
			n.log.Warn("ownership reload failed", "error", err)
			return
		}
	}
	n.lastValid.Store(start.UnixNano())
	if !n.valid.Load() {
		n.mu.RLock()
		owned := len(n.owned)
		n.mu.RUnlock()
		n.log.Info("writes enabled", "owned_buckets", owned)
	}
	n.valid.Store(true)
	n.stopLogged = false
	n.renewLeader(c)
}

func (n *Node) reloadOwned(ctx context.Context) error {
	all, err := n.store.Buckets(ctx)
	if err != nil {
		return err
	}
	owned := map[int]int64{}
	for _, b := range all {
		if b.Owner == n.cfg.ID {
			owned[BucketOf(b.ID)] = b.OwnerEpoch
		}
	}
	n.mu.Lock()
	lost := []int{}
	for b := range n.owned {
		if _, ok := owned[b]; !ok {
			lost = append(lost, b)
		}
	}
	n.owned = owned
	for b := range n.draining {
		if _, ok := owned[b]; !ok {
			delete(n.draining, b)
		}
	}
	n.buckets = all
	n.mu.Unlock()
	if len(lost) > 0 {
		n.log.Warn("buckets lost to another instance", "buckets", ranges(lost))
	}
	return nil
}

func (n *Node) checkSelfStop() {
	last := n.lastValid.Load()
	if last == 0 || !n.valid.Load() {
		return
	}
	if time.Since(time.Unix(0, last)) > SelfStop {
		n.valid.Store(false)
		if !n.stopLogged {
			n.log.Error("self-stop: no confirmed renewal; all writes stopped", "since_last_renewal", time.Since(time.Unix(0, last)).Round(time.Second).String())
			n.stopLogged = true
		}
		n.work.StopWrites()
	}
}

func (n *Node) renewLeader(ctx context.Context) {
	n.mu.RLock()
	isLeader, term := n.isLeader, n.leader.Term
	n.mu.RUnlock()
	if !isLeader {
		return
	}
	ok, err := n.store.RenewLeader(ctx, n.cfg.ID, term)
	if err != nil {
		n.log.Warn("leader renewal failed", "error", err)
		return
	}
	if !ok {
		n.mu.Lock()
		n.isLeader = false
		n.mu.Unlock()
		n.log.Warn("leadership lost", "term", term)
	}
}

// refresh reads the shared state and acts on it.
func (n *Node) refresh(ctx context.Context) {
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	now, err := n.store.ServerTime(c, n.cfg.ID)
	if err != nil {
		n.log.Warn("database time unavailable", "error", err)
		return
	}
	leader, err := n.store.Leader(c)
	if errors.Is(err, mongo.ErrNoDocuments) {
		if err = n.init(c); err != nil {
			n.log.Warn("cluster init failed", "error", err)
		}
		return
	}
	if err != nil {
		n.log.Warn("leader record unavailable", "error", err)
		return
	}
	members, err := n.store.Members(c)
	if err != nil {
		n.log.Warn("member list unavailable", "error", err)
		return
	}
	buckets, err := n.store.Buckets(c)
	if err != nil {
		n.log.Warn("bucket list unavailable", "error", err)
		return
	}
	n.mu.Lock()
	n.leader, n.members, n.buckets = leader, members, buckets
	n.isLeader = leader.Owner == n.cfg.ID && Live(leader.Renewed, now)
	n.mu.Unlock()

	full := fullMembers(members, now)
	n.electLeader(c, leader, full, now)
	leader = n.currentLeader()
	n.maintainSingleOwner(c, leader, members, full, now)
	leader = n.currentLeader()
	if n.isLeaderNow() {
		n.switchMode(c, leader, full)
		n.sweepMembers(c, now)
		n.rebalance(c, n.currentLeader(), buckets, members, full, now)
	}
	leader = n.currentLeader()
	n.balance(c, leader, buckets, members, full, now)
}

func (n *Node) currentLeader() Leader {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.leader
}

func (n *Node) isLeaderNow() bool {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.isLeader
}

// fullMembers are live, compatible, non-canary, non-draining members, sorted.
func fullMembers(members []Member, now time.Time) []string {
	var out []string
	for _, m := range members {
		if m.Alive(now) && m.Protocol == Protocol && !m.Canary && !m.Draining {
			out = append(out, m.ID)
		}
	}
	sort.Strings(out)
	return out
}

func memberByID(members []Member, id string) (Member, bool) {
	for _, m := range members {
		if m.ID == id {
			return m, true
		}
	}
	return Member{}, false
}

func (n *Node) eligible() bool {
	return !n.cfg.Canary && !n.stopping.Load() && n.valid.Load()
}

func (n *Node) electLeader(ctx context.Context, l Leader, full []string, now time.Time) {
	if !n.eligible() || (l.Owner != "" && Live(l.Renewed, now)) {
		return
	}
	// Only the first eligible member by rendezvous tries, to avoid a stampede;
	// any member tries when the preferred one is not live.
	order := rendezvous("leader", full)
	if len(order) > 0 && order[0] != n.cfg.ID {
		return
	}
	ok, err := n.store.TakeLeader(ctx, n.cfg.ID, l, now)
	if err != nil {
		n.log.Warn("leader takeover failed", "error", err)
		return
	}
	if ok {
		fresh, err := n.store.Leader(ctx)
		if err == nil {
			n.mu.Lock()
			n.leader, n.isLeader = fresh, true
			n.mu.Unlock()
			n.log.Info("became leader", "term", fresh.Term, "previous", l.Owner, "mode", fresh.Mode)
		}
	}
}

// maintainSingleOwner replaces an invalid single-mode owner. Any instance can
// do it; the conditional update keeps one winner.
func (n *Node) maintainSingleOwner(ctx context.Context, l Leader, members []Member, full []string, now time.Time) {
	if l.Mode != ModeSingle || !n.eligible() {
		return
	}
	if l.SingleOwner != "" {
		m, ok := memberByID(members, l.SingleOwner)
		if ok && m.Alive(now) && !(m.Draining && m.Buckets == 0) {
			return
		}
	}
	order := rendezvous("single", full)
	if len(order) == 0 {
		return
	}
	ok, err := n.store.SetSingleOwner(ctx, l.ModeEpoch, l.SingleOwner, order[0])
	if err != nil {
		n.log.Warn("single owner update failed", "error", err)
		return
	}
	if ok {
		n.log.Info("single owner changed", "previous", l.SingleOwner, "next", order[0], "mode_epoch", l.ModeEpoch)
		if fresh, err := n.store.Leader(ctx); err == nil {
			n.mu.Lock()
			n.leader = fresh
			n.mu.Unlock()
		}
	}
}

// switchMode applies the desired mode once every live full member asks for it.
func (n *Node) switchMode(ctx context.Context, l Leader, full []string) {
	if len(full) == 0 {
		return
	}
	n.mu.RLock()
	members := n.members
	n.mu.RUnlock()
	desired := ""
	for _, id := range full {
		m, _ := memberByID(members, id)
		if desired == "" {
			desired = m.Desired
		}
		if m.Desired != desired {
			return
		}
	}
	if desired == l.Mode || (desired != ModeSingle && desired != ModeMulti) {
		return
	}
	single := ""
	if desired == ModeSingle {
		// Prefer the instance that already holds the most buckets.
		single = rendezvous("single", full)[0]
		best := -1
		for _, id := range full {
			if m, _ := memberByID(members, id); m.Buckets > best {
				best, single = m.Buckets, id
			}
		}
	}
	ok, err := n.store.SetMode(ctx, n.cfg.ID, l.Term, l.ModeEpoch, desired, single)
	if err != nil {
		n.log.Warn("mode switch failed", "error", err)
		return
	}
	if ok {
		n.log.Info("mode switched", "from", l.Mode, "to", desired, "mode_epoch", l.ModeEpoch+1, "single_owner", single, "term", l.Term)
		if fresh, err := n.store.Leader(ctx); err == nil {
			n.mu.Lock()
			n.leader = fresh
			n.mu.Unlock()
		}
	}
}

func (n *Node) sweepMembers(ctx context.Context, now time.Time) {
	if time.Since(n.lastSweep) < 10*time.Minute {
		return
	}
	n.lastSweep = time.Now()
	gone, err := n.store.RemoveMembersRenewedBefore(ctx, now.Add(-MemberRetention))
	if err != nil {
		n.log.Warn("member cleanup failed", "error", err)
		return
	}
	for _, m := range gone {
		n.log.Info("removed expired member", "member", m.ID, "pod", m.Pod, "last_renewal", m.Renewed)
		if n.cfg.MemberGone != nil {
			n.cfg.MemberGone(m)
		}
	}
}

// desiredOwner decides who should hold a bucket.
func desiredOwner(l Leader, b Bucket, members []Member, full []string, now time.Time) string {
	in := func(id string) bool {
		for _, f := range full {
			if f == id {
				return true
			}
		}
		return false
	}
	if l.Mode == ModeSingle {
		return l.SingleOwner
	}
	if b.Target != "" && in(b.Target) {
		return b.Target
	}
	if b.Owner != "" && !b.Released && Live(b.Renewed, now) {
		if m, ok := memberByID(members, b.Owner); ok && !m.Draining {
			return b.Owner
		}
	}
	order := rendezvous(b.ID, full)
	if len(order) == 0 {
		return ""
	}
	return order[0]
}

// balance claims buckets assigned to me and hands over buckets assigned to
// others.
func (n *Node) balance(ctx context.Context, l Leader, buckets []Bucket, members []Member, full []string, now time.Time) {
	var claimed, confirmed, takeovers []int
	previous := map[string]int{}
	var release []int
	for _, b := range buckets {
		id := BucketOf(b.ID)
		want := desiredOwner(l, b, members, full, now)
		free := b.Owner == "" || b.Released || !Live(b.Renewed, now)
		n.mu.RLock()
		_, mine := n.owned[id]
		n.mu.RUnlock()
		switch {
		case mine && b.Owner != n.cfg.ID:
			// Lost without our knowledge: renew() will reconcile.
		case mine && (n.cfg.Canary || (want != "" && want != n.cfg.ID)):
			release = append(release, id)
		case !mine && free && want == n.cfg.ID && n.eligible():
			got, ok, err := n.store.ClaimBucket(ctx, b, n.cfg.ID, now)
			if err != nil {
				n.log.Warn("bucket claim failed", "bucket", b.ID, "error", err)
				continue
			}
			if !ok {
				continue
			}
			n.mu.Lock()
			n.owned[id] = got.OwnerEpoch
			n.mu.Unlock()
			claimed = append(claimed, id)
			if b.Owner == "" || b.Released {
				confirmed = append(confirmed, id)
			} else {
				takeovers = append(takeovers, id)
				previous[b.Owner]++
			}
		}
	}
	if len(claimed) > 0 {
		n.log.Info("buckets claimed", "count", len(claimed), "buckets", ranges(claimed), "after_release", len(confirmed), "unconfirmed_takeovers", len(takeovers), "previous_owners", fmt.Sprint(previous), "mode", l.Mode)
	}
	if len(release) > 0 {
		n.handover(ctx, release, false)
	}
}

// handover drains buckets and records confirmed releases.
func (n *Node) handover(ctx context.Context, buckets []int, urgent bool) []int {
	n.mu.Lock()
	started := []int{}
	force := urgent
	for _, b := range buckets {
		t, ok := n.draining[b]
		if !ok {
			n.draining[b] = time.Now()
			started = append(started, b)
		} else if time.Since(t) > HandoffPatience {
			force = true
		}
	}
	n.mu.Unlock()
	if len(started) > 0 {
		n.log.Info("handover started", "buckets", ranges(started), "urgent", urgent)
	}
	idle := n.work.Drain(buckets, force)
	var released []int
	for _, b := range idle {
		n.mu.RLock()
		epoch, mine := n.owned[b]
		n.mu.RUnlock()
		if !mine {
			continue
		}
		ok, err := n.store.ReleaseBucket(ctx, BucketID(b), n.cfg.ID, epoch)
		if err != nil {
			n.log.Warn("bucket release failed", "bucket", BucketID(b), "error", err)
			continue
		}
		n.mu.Lock()
		delete(n.owned, b)
		delete(n.draining, b)
		n.mu.Unlock()
		if ok {
			released = append(released, b)
		}
	}
	if len(released) > 0 {
		n.log.Info("buckets released", "count", len(released), "buckets", ranges(released))
	}
	return released
}

// Shutdown hands over every bucket (SIGTERM). Buckets whose work does not end
// before ctx expires are left for an unconfirmed takeover.
// Shutdown hands buckets over, then leaves the cluster, all before ctx's
// deadline (2 s of it are kept for leaving). Buckets not handed over in time
// stay with this member and are taken over after its lease expires.
func (n *Node) Shutdown(ctx context.Context) {
	n.stopping.Store(true)
	n.log.Info("shutdown: handing over buckets")
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(15 * time.Second)
	}
	handoverBy := deadline.Add(-2 * time.Second)
	for {
		n.mu.RLock()
		var all []int
		for b := range n.owned {
			all = append(all, b)
		}
		n.mu.RUnlock()
		if len(all) == 0 {
			break
		}
		if !time.Now().Before(handoverBy) {
			n.log.Warn("shutdown: work did not end in time; buckets left for takeover", "buckets", len(all))
			goto done
		}
		until := time.Now().Add(5 * time.Second)
		if handoverBy.Before(until) {
			until = handoverBy
		}
		c, cancel := context.WithDeadline(context.Background(), until)
		n.handover(c, all, true)
		cancel()
		select {
		case <-ctx.Done():
			n.mu.RLock()
			left := len(n.owned)
			n.mu.RUnlock()
			n.log.Warn("shutdown: work did not end in time; buckets left for takeover", "buckets", left)
			goto done
		case <-time.After(200 * time.Millisecond):
		}
	}
done:
	leaveBy := deadline
	if soon := time.Now().Add(500 * time.Millisecond); leaveBy.Before(soon) {
		leaveBy = soon
	}
	c, cancel := context.WithDeadline(context.Background(), leaveBy)
	defer cancel()
	l := n.currentLeader()
	n.mu.RLock()
	left := len(n.owned)
	n.mu.RUnlock()
	if l.Mode == ModeSingle && l.SingleOwner == n.cfg.ID && left == 0 {
		if ok, err := n.store.SetSingleOwner(c, l.ModeEpoch, n.cfg.ID, ""); err == nil && ok {
			n.log.Info("single owner cleared on shutdown")
		}
	}
	if n.isLeaderNow() {
		if err := n.store.ResignLeader(c, n.cfg.ID); err == nil {
			n.log.Info("leadership resigned")
		}
	}
	if err := n.store.Leave(c, n.cfg.ID); err != nil {
		n.log.Warn("member leave failed", "error", err)
	}
}

// ranges renders bucket sets compactly, e.g. "00-3f,80".
func ranges(b []int) string {
	if len(b) == 0 {
		return ""
	}
	s := append([]int(nil), b...)
	sort.Ints(s)
	var parts []string
	start, prev := s[0], s[0]
	flush := func() {
		if start == prev {
			parts = append(parts, BucketID(start))
		} else {
			parts = append(parts, BucketID(start)+"-"+BucketID(prev))
		}
	}
	for _, v := range s[1:] {
		if v == prev+1 {
			prev = v
			continue
		}
		flush()
		start, prev = v, v
	}
	flush()
	return strings.Join(parts, ",")
}

// Route names the instance holding a repository's bucket: its address, or
// self when this instance holds it. An empty address means unknown (no live
// owner); the caller then handles the request itself.
func (n *Node) Route(repoID string) (address string, self bool) {
	b := BucketOf(repoID)
	if b < 0 {
		return "", false
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	if _, mine := n.owned[b]; mine {
		return "", true
	}
	if b >= len(n.buckets) {
		return "", false
	}
	owner := n.buckets[b].Owner
	for _, m := range n.members {
		if m.ID == owner && !m.Left {
			return m.Address, false
		}
	}
	return "", false
}

// Serving counts live members that receive traffic (including canaries).
func (n *Node) Serving() int {
	n.mu.RLock()
	defer n.mu.RUnlock()
	now := n.Clock.Now()
	count := 0
	for _, m := range n.members {
		if m.Alive(now) && !m.Draining {
			count++
		}
	}
	if count < 1 {
		count = 1
	}
	return count
}

// HeavyGit waits for this instance's single heavy-Git turn and a cluster
// slot, logging while it waits. The returned release must be called.
func (n *Node) HeavyGit(ctx context.Context, what string) (func(), error) {
	select {
	case n.heavy <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	started, logged := time.Now(), false
	for {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		var id string
		now, err := n.store.ServerTime(c, n.cfg.ID)
		ok := false
		if err == nil {
			id, ok, err = n.store.AcquireHeavySlot(c, n.cfg.ID, now)
		}
		cancel()
		if ok {
			if logged {
				n.log.Info("heavy git slot acquired", "work", what, "waited", time.Since(started).Round(time.Second).String(), "slot", id)
			}
			return func() {
				c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = n.store.ReleaseHeavySlot(c, id, n.cfg.ID)
				<-n.heavy
			}, nil
		}
		if !logged {
			n.log.Info("waiting for a heavy git slot", "work", what, "slots", HeavyGitSlots, "error", err)
			logged = true
		}
		select {
		case <-ctx.Done():
			<-n.heavy
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// IsLeader reports whether this instance holds the leader lease.
func (n *Node) IsLeader() bool { return n.isLeaderNow() }
