package cluster

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Integration tests need a MongoDB 4.0 replica set, e.g.
// docker run -p 127.0.0.1:27417:27017 mongo:4.0 --replSet rs0 and rs.initiate().
func testStore(t *testing.T) *Store {
	uri := os.Getenv("SOURCEGRAPH_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("SOURCEGRAPH_TEST_MONGO_URI not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := c.Database(fmt.Sprintf("cluster_test_%d", time.Now().UnixNano()))
	t.Cleanup(func() {
		db.Drop(context.Background())
		c.Disconnect(context.Background())
	})
	return NewStore(db)
}

func fastTiming(t *testing.T) {
	saved := []time.Duration{Lease, RenewInterval, RefreshInterval, SelfStop, tickInterval}
	Lease, RenewInterval, RefreshInterval, SelfStop, tickInterval = 3*time.Second, 400*time.Millisecond, 300*time.Millisecond, 1500*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() {
		Lease, RenewInterval, RefreshInterval, SelfStop, tickInterval = saved[0], saved[1], saved[2], saved[3], saved[4]
	})
}

type fakeWork struct {
	mu      sync.Mutex
	busy    map[int]bool
	stopped int
}

func (f *fakeWork) Drain(b []int, force bool) []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var idle []int
	for _, v := range b {
		if !f.busy[v] || force {
			delete(f.busy, v)
			idle = append(idle, v)
		}
	}
	return idle
}
func (f *fakeWork) StopWrites() { f.mu.Lock(); f.stopped++; f.mu.Unlock() }

type testNode struct {
	*Node
	cancel context.CancelFunc
	done   chan struct{}
}

func start(t *testing.T, s *Store, id, desired string, canary bool) *testNode {
	n := NewNode(Config{ID: id, Pod: id, Desired: desired, Canary: canary, Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))}, s, &fakeWork{busy: map[int]bool{}})
	ctx, cancel := context.WithCancel(context.Background())
	tn := &testNode{Node: n, cancel: cancel, done: make(chan struct{})}
	go func() { n.Run(ctx); close(tn.done) }()
	t.Cleanup(func() { cancel(); <-tn.done })
	return tn
}

func (n *testNode) kill() { n.cancel(); <-n.done }

// writers checks that each bucket has at most one writer and returns counts.
func writers(t *testing.T, nodes ...*testNode) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for b := 0; b < Buckets; b++ {
		id := BucketID(b) + "00"
		w := 0
		for _, n := range nodes {
			if n.CanWrite(id) {
				w++
				counts[n.ID()]++
			}
		}
		if w > 1 {
			t.Fatalf("bucket %02x has %d writers", b, w)
		}
	}
	return counts
}

func eventually(t *testing.T, d time.Duration, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestSingleModeOneOwnerAndHandover(t *testing.T) {
	fastTiming(t)
	s := testStore(t)
	a := start(t, s, "a", ModeSingle, false)
	b := start(t, s, "b", ModeSingle, false)
	c := start(t, s, "c", ModeSingle, true)
	var owner *testNode
	eventually(t, 10*time.Second, "single owner holds all buckets", func() bool {
		w := writers(t, a, b, c)
		for _, n := range []*testNode{a, b} {
			if w[n.ID()] == Buckets {
				owner = n
				return true
			}
		}
		return false
	})
	if c.CanWrite("0000") {
		t.Fatal("canary must not write")
	}
	other := a
	if owner == a {
		other = b
	}
	// Graceful stop: confirmed release, the other instance takes over quickly.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	owner.Shutdown(ctx)
	cancel()
	owner.kill()
	eventually(t, 5*time.Second, "handover after shutdown", func() bool { return writers(t, a, b, c)[other.ID()] == Buckets })
	l, _ := s.Leader(context.Background())
	if l.SingleOwner != other.ID() {
		t.Fatalf("single owner %q, want %q", l.SingleOwner, other.ID())
	}
}

func TestSingleOwnerCrashIsTakenOverAfterLease(t *testing.T) {
	fastTiming(t)
	s := testStore(t)
	a := start(t, s, "a", ModeSingle, false)
	eventually(t, 10*time.Second, "a owns all", func() bool { return writers(t, a)["a"] == Buckets })
	b := start(t, s, "b", ModeSingle, false)
	time.Sleep(time.Second)
	if writers(t, a, b)["b"] != 0 {
		t.Fatal("b must not take buckets from a live owner")
	}
	a.kill() // no release
	began := time.Now()
	eventually(t, 15*time.Second, "takeover", func() bool { return writers(t, b)["b"] == Buckets })
	if time.Since(began) < Lease-time.Second {
		t.Fatalf("takeover after %s, before the lease could expire", time.Since(began))
	}
	bk, _ := s.Buckets(context.Background())
	if bk[0].OwnerEpoch < 2 {
		t.Fatalf("owner epoch %d, want incremented", bk[0].OwnerEpoch)
	}
}

func TestModeSwitchAfterAllMembersDesire(t *testing.T) {
	fastTiming(t)
	s := testStore(t)
	a := start(t, s, "a", ModeSingle, false)
	eventually(t, 10*time.Second, "a owns all", func() bool { return writers(t, a)["a"] == Buckets })
	b := start(t, s, "b", ModeMulti, false)
	time.Sleep(2 * time.Second)
	if l, _ := s.Leader(context.Background()); l.Mode != ModeSingle {
		t.Fatalf("mode changed before every member desired it: %s", l.Mode)
	}
	// Redeploy a with the new desire.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	a.Shutdown(ctx)
	cancel()
	a.kill()
	a2 := start(t, s, "a2", ModeMulti, false)
	eventually(t, 10*time.Second, "mode switched", func() bool {
		l, _ := s.Leader(context.Background())
		return l.Mode == ModeMulti
	})
	eventually(t, 10*time.Second, "all buckets owned", func() bool {
		w := writers(t, a2, b)
		return w["a2"]+w["b"] == Buckets
	})
}

func TestPlanMovesSpreadsFromOneOwner(t *testing.T) {
	owners := map[int]string{}
	for b := 0; b < Buckets; b++ {
		owners[b] = "a"
	}
	loads := make([]BucketLoad, Buckets)
	loads[3] = BucketLoad{Cost: 500, Busy: true}
	moves := planMoves(owners, loads, []string{"a", "b", "c"}, 32, 1.3)
	if len(moves) != 32 {
		t.Fatalf("%d moves", len(moves))
	}
	if moves[3] != "" {
		t.Fatal("busy bucket moved")
	}
}

func TestMultiModeSpreadsBuckets(t *testing.T) {
	fastTiming(t)
	saved := MembershipSettle
	MembershipSettle = 500 * time.Millisecond
	defer func() { MembershipSettle = saved }()
	s := testStore(t)
	loads := func(context.Context) ([]BucketLoad, error) { return make([]BucketLoad, Buckets), nil }
	var nodes []*testNode
	for i, id := range []string{"a", "b", "c"} {
		if i == 1 {
			eventually(t, 10*time.Second, "a owns all", func() bool { return writers(t, nodes...)["a"] == Buckets })
		}
		n := NewNode(Config{ID: id, Pod: id, Desired: ModeMulti, BucketLoads: loads, Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))}, s, &fakeWork{busy: map[int]bool{}})
		ctx, cancel := context.WithCancel(context.Background())
		tn := &testNode{Node: n, cancel: cancel, done: make(chan struct{})}
		go func() { n.Run(ctx); close(tn.done) }()
		t.Cleanup(func() { cancel(); <-tn.done })
		nodes = append(nodes, tn)
	}
	eventually(t, 30*time.Second, "buckets spread over three members", func() bool {
		w := writers(t, nodes...)
		return w["a"]+w["b"]+w["c"] == Buckets && w["a"] > 40 && w["b"] > 40 && w["c"] > 40
	})
}
