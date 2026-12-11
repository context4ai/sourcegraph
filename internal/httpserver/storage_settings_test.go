package httpserver

import (
	"fmt"
	"testing"

	"github.com/context4ai/sourcegraph/internal/sitesettings"
)

// The capacity section is named "storage"; the data directory has its own path.
func TestStorageCapacityAndDataDirectoryAreSeparateEndpoints(t *testing.T) {
	admin := hexID("admin")
	s := newSite(t, map[string]string{"admin": admin}, admin)

	rev := s.settings.Snapshot().Storage.Revision
	code, out := s.call(admin, "PATCH", sitesettings.AdminPath+"/storage", fmt.Sprintf(`{"revision":%d,"values":{"capacity_gib":2048}}`, rev))
	if code != 200 {
		t.Fatalf("save capacity: %d %v", code, out)
	}
	if got := s.settings.Snapshot().Storage.Values.CapacityGiB; got != 2048 {
		t.Fatalf("capacity after save = %d", got)
	}

	code, out = s.call(admin, "GET", sitesettings.AdminPath+"/storage-directory", "")
	if code != 200 || out["values"] == nil || out["effective_directory"] == nil {
		t.Fatalf("read data directory: %d %v", code, out)
	}
	code, out = s.call(admin, "PATCH", sitesettings.AdminPath+"/storage-directory", `{"revision":999,"base_directory":"/data/code","create":false}`)
	if meta, _ := out["Meta"].(map[string]any); code != 412 || meta["Code"] != "SETTINGS_REVISION_CONFLICT" {
		t.Fatalf("data directory save with a stale revision: %d %v", code, out)
	}
	if code, _ = s.call("", "GET", sitesettings.AdminPath+"/storage-directory", ""); code != 401 {
		t.Fatalf("anonymous data directory read: %d", code)
	}
}
