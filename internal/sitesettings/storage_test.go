package sitesettings

import (
	"context"
	"testing"
)

// The storage allocation defaults to 10,000 GiB; an administrator may change
// it, and only whole positive GiB values are accepted.
func TestStorageCapacitySetting(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, NewMemoryStore(), true)
	if err != nil {
		t.Fatal(err)
	}
	if bytes, set := s.StorageCapacity(); bytes != 10000<<30 || set {
		t.Fatalf("default: %d %v", bytes, set)
	}
	for _, bad := range []string{`{"capacity_gib":0}`, `{"capacity_gib":-1}`, `{"capacity_gib":"10"}`, `{}`} {
		if _, err := s.Update(ctx, StorageName, 1, []byte(bad), "t"); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	if _, err := s.Update(ctx, StorageName, 1, []byte(`{"capacity_gib":20000}`), "t"); err != nil {
		t.Fatal(err)
	}
	if err := s.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if bytes, set := s.StorageCapacity(); bytes != 20000<<30 || !set {
		t.Fatalf("updated: %d %v", bytes, set)
	}
	// A database written before the section existed still loads, with the default.
	store := NewMemoryStore()
	if _, err := New(ctx, store, true); err != nil {
		t.Fatal(err)
	}
	records, _ := store.Load(ctx)
	older := []Record{}
	for _, r := range records {
		if r.Name != StorageName {
			older = append(older, r)
		}
	}
	snap, err := snapshot(older)
	if err != nil || snap.Storage.Values.CapacityGiB != DefaultStorageCapacityGiB {
		t.Fatalf("older database: %+v %v", snap.Storage, err)
	}
}
