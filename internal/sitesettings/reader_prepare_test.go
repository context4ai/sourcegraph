package sitesettings

import (
	"context"
	"testing"

	"github.com/context4ai/sourcegraph/internal/contract"
)

// Reader preparation is on by default with the documented limits; every
// field is required and bounded; a database without the section loads the
// defaults.
func TestReaderPrepareSetting(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, NewMemoryStore(), true)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.ReaderPrepare(); got != contract.DefaultReaderPrepare || !got.Enabled || got.UserPerHour != 50 || got.UserActive != 5 || got.RepositoryPerHour != 10 || got.RepositoryActive != 10 || got.Snapshots != 50 || got.RetentionDays != 7 {
		t.Fatalf("default: %+v", got)
	}
	for _, bad := range []string{`{"enabled":true}`, `{"enabled":true,"user_per_hour":0,"user_active":5,"repository_per_hour":10,"repository_active":10,"snapshots":50,"retention_days":7}`, `{"enabled":true,"user_per_hour":50,"user_active":5,"repository_per_hour":10,"repository_active":10,"snapshots":50,"retention_days":31}`, `{"enabled":"yes","user_per_hour":50,"user_active":5,"repository_per_hour":10,"repository_active":10,"snapshots":50,"retention_days":7}`} {
		if _, err := s.Update(ctx, ReaderPrepareName, 1, []byte(bad), "t"); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	if _, err := s.Update(ctx, ReaderPrepareName, 1, []byte(`{"enabled":false,"user_per_hour":20,"user_active":2,"repository_per_hour":5,"repository_active":3,"snapshots":10,"retention_days":3}`), "t"); err != nil {
		t.Fatal(err)
	}
	if err := s.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.ReaderPrepare(); got.Enabled || got.UserPerHour != 20 || got.Snapshots != 10 || got.RetentionDays != 3 {
		t.Fatalf("updated: %+v", got)
	}
	store := NewMemoryStore()
	if _, err := New(ctx, store, true); err != nil {
		t.Fatal(err)
	}
	records, _ := store.Load(ctx)
	older := []Record{}
	for _, r := range records {
		if r.Name != ReaderPrepareName {
			older = append(older, r)
		}
	}
	snap, err := snapshot(older)
	if err != nil || snap.ReaderPrepare.Values != contract.DefaultReaderPrepare {
		t.Fatalf("older database: %+v %v", snap.ReaderPrepare, err)
	}
}
