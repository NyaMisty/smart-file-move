//go:build linux

package merge

import "testing"

func TestWithin(t *testing.T) {
	cases := []struct {
		parent, child string
		want          bool
	}{
		{"/a", "/a/b", true},
		{"/a", "/a", true},
		{"/a", "/ab", false},
		{"/a", "/a/b/c/d", true},
		{"/a/b", "/a", false},
		{"/a/b", "/a/bc", false},
		{"/", "/foo", true}, // root must not be special-cased away
		{"/", "/", true},
		{"/data/src", "/data/src-dst", false},
		{"/data/src", "/data/src/dst", true},
	}
	for _, c := range cases {
		if got := within(c.parent, c.child); got != c.want {
			t.Errorf("within(%q, %q) = %v, want %v", c.parent, c.child, got, c.want)
		}
	}
}
