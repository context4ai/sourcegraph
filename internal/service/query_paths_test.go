package service

import (
	"reflect"
	"testing"
)

func TestQueryPathsAcceptRgSpellings(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want []string
	}{
		{[]string{"./src", "lib/", "src"}, []string{"lib", "src"}},
		{[]string{"."}, []string{}},
		{[]string{"./", "src"}, []string{}},
		{[]string{"a/b/"}, []string{"a/b"}},
	} {
		got, err := queryPaths(tc.in)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%q: got %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range [][]string{{""}, {"/src"}, {"/"}, {"../x"}, {"a/../b"}, {".git"}, {"src/.git/"}} {
		if _, err := queryPaths(bad); err == nil {
			t.Fatalf("%q should be rejected", bad)
		}
	}
}
