package service

import (
	"context"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/cluster"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
	"go.mongodb.org/mongo-driver/bson"
)

type observationStore struct {
	Store
	rows []control.Observation
}

func (o observationStore) RecentObservations(context.Context, time.Time, int) ([]control.Observation, error) {
	return o.rows, nil
}

// Everyone reads instances and coordination; repository traffic and member
// addresses stay with administrators.
func TestInstancesAndClusterForTheCaller(t *testing.T) {
	payload := bson.M{"requests_60m": 3, "repo_requests_60m": []any{bson.M{"repo": "team/private", "requests": 3}}}
	s := &Service{DB: observationStore{rows: []control.Observation{{InstanceID: "a", Payload: payload, ObservedAt: time.Now()}}}}
	s.UseClusterStatus(func() any {
		return cluster.Status{Mode: "multi", Members: []cluster.Member{{ID: "a", Pod: "pod-a", Address: "[fd00::1]:9391"}}}
	})
	visitor := identity.WithAnonymous(context.Background(), "203.0.113.9")
	admin := identity.WithAdmin(context.Background())

	v, err := s.InstancesFor(visitor)
	if err != nil {
		t.Fatal(err)
	}
	got := v.(map[string]any)["instances"].([]control.Observation)[0].Payload
	if _, ok := got["repo_requests_60m"]; ok || got["requests_60m"] != 3 {
		t.Fatalf("visitor payload: %v", got)
	}
	if _, ok := payload["repo_requests_60m"]; !ok {
		t.Fatal("redaction must not change the stored observation")
	}
	v, _ = s.InstancesFor(admin)
	if _, ok := v.(map[string]any)["instances"].([]control.Observation)[0].Payload["repo_requests_60m"]; !ok {
		t.Fatal("administrators keep repository traffic")
	}

	if m := s.ClusterStatusFor(visitor).(cluster.Status).Members[0]; m.Address != "" || m.Pod != "pod-a" {
		t.Fatalf("visitor member: %+v", m)
	}
	if m := s.ClusterStatusFor(admin).(cluster.Status).Members[0]; m.Address == "" {
		t.Fatal("administrators keep member addresses")
	}
	if m := s.ClusterStatusFor(visitor).(cluster.Status).Members[0]; m.Address != "" {
		t.Fatal("redaction must not leak through a shared member slice")
	}
}
