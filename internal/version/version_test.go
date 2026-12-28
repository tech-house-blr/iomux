package version

import "testing"

func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v1.1.1", "v1.1.1", 0},
		{"v1.1.1", "v1.1.2", -1},
		{"v1.2.0", "v1.1.9", 1},
		{"v1.10.0", "v1.2.0", 1},
		{"1.1.1", "v1.1.1", 0},
		{"dev", "v1.1.1", -1},
		{"v1.2.0-rc1", "v1.2.0", -1},
		{"v1.2.0", "v1.2.0-rc1", 1},
		{"v1.2.0-alpha", "v1.2.0-beta", -1},
		{"v1.2.0-rc1", "v1.2.0-rc1", 0},
		{"v1.1.1-3-g6948b11", "v1.1.1", 1},
		{"v1.1.1-3-g6948b11-dirty", "v1.1.1", 1},
		{"v1.1.1-3-g6948b11", "v1.2.0", -1},
		{"v1.1.1-3-g6948b11", "v1.1.2", -1},
	}
	for _, tc := range cases {
		if got := Compare(tc.a, tc.b); got != tc.want {
			t.Fatalf("Compare(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
