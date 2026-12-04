package app

import "testing"

func TestNewerVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"0.5.8", "0.5.7", true},
		{"v0.6.0", "0.5.7", true},
		{"0.5.7", "0.5.7", false},
		{"0.5.6", "0.5.7", false},
		{"1.0.0", "0.99.99", true},
		{"0.10.0", "0.9.0", true},
		{"0.5.7-beta.1", "0.5.7", false},
	}
	for _, c := range cases {
		if got := newerVersion(c.a, c.b); got != c.want {
			t.Errorf("newerVersion(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
