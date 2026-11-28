package sso

import (
	"strings"
	"testing"
)

func TestRenameScope(t *testing.T) {
	for _, c := range []struct {
		in       []string
		from, to string
		drop     bool
		want     string
	}{
		{[]string{"test", "live"}, "TEST", "qa", true, "live,qa"},
		{[]string{"test"}, "test", "qa", false, "test,qa"},
		{[]string{"test", "qa"}, "test", "QA", true, "qa"},
		{[]string{"Test"}, "test", "test", true, "test"},
		{[]string{"live"}, "test", "qa", true, "live"},
	} {
		if got := strings.Join(RenameScope(c.in, c.from, c.to, c.drop), ","); got != c.want {
			t.Errorf("%v %s→%s drop=%v: %s, want %s", c.in, c.from, c.to, c.drop, got, c.want)
		}
	}
}
