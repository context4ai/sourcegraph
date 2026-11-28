package sitesettings

import (
	"context"
	"testing"
	"time"
)

// A database written before the appearance section existed still loads.
func TestSnapshotWithoutAppearance(t *testing.T) {
	now := time.Now()
	records := []Record{
		{Name: RepositoryDefaultsName, Revision: 1, Values: map[string]any{"git_timeout_minutes": 15, "retention_mode": "days", "retention_days": 30, "retention_count": 20}, UpdatedAt: now, UpdatedBy: "t"},
		{Name: AccessName, Revision: 1, Values: map[string]any{"public_read": true, "allow_user_repositories": false}, UpdatedAt: now, UpdatedBy: "t"},
		{Name: CodeSourceName, Revision: 1, Values: map[string]any{"name": "", "host": "", "username": ""}, UpdatedAt: now, UpdatedBy: "t"},
	}
	snap, err := snapshot(records)
	if err != nil || snap.Appearance.Values.SiteName != "" {
		t.Fatalf("without appearance: %+v %v", snap.Appearance, err)
	}
	records = append(records, Record{Name: AppearanceName, Revision: 2, Values: map[string]any{"site_name": "Team Sourcegraph"}, UpdatedAt: now, UpdatedBy: "t"})
	if snap, err = snapshot(records); err != nil || snap.Appearance.Values.SiteName != "Team Sourcegraph" {
		t.Fatalf("with appearance: %+v %v", snap.Appearance, err)
	}
	if _, err := snapshot(records[1:]); err == nil {
		t.Fatal("a missing required section was accepted")
	}
}

// Each section is checked against its own revision: an access section saved
// more often than the others must not block saving appearance or the proxy.
func TestUpdateUsesTheSectionsOwnRevision(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, NewMemoryStore(), true)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 2; i++ {
		if _, err = s.Update(ctx, AccessName, i, []byte(`{"public_read":true,"allow_user_repositories":true}`), "t"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.Update(ctx, AppearanceName, 1, []byte(`{"site_name":"Team Sourcegraph"}`), "t"); err != nil {
		t.Fatalf("appearance: %v", err)
	}
	if _, err = s.Update(ctx, GitHubProxyName, 1, []byte(`{"enabled":true,"env":"https_proxy=http://proxy.example:8118"}`), "t"); err != nil {
		t.Fatalf("github proxy: %v", err)
	}
}
