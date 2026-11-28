package control

import (
	"strings"
	"testing"
)

func TestNormalizeTags(t *testing.T) {
	got, err := NormalizeTags([]string{" test ", "Test", "直播", "live_v2.1", ""})
	if err != nil || strings.Join(got, ",") != "test,直播,live_v2.1" {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range []string{"a b", "a,b", strings.Repeat("x", MaxTagLength+1)} {
		if _, err := NormalizeTags([]string{bad}); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	many := make([]string, MaxTags+1)
	for i := range many {
		many[i] = "t" + strings.Repeat("x", i)
	}
	if _, err := NormalizeTags(many); err == nil {
		t.Fatal("accepted too many tags")
	}
	if got, err := NormalizeTags(nil); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v %v", got, err)
	}
}
