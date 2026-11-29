package terms

import "testing"

func TestAllowedReleaseURL(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"https://github.com/neowj/goshell/releases/tag/v0.15.0", true},
		{"https://github.com/neowj/goshell", true},
		{"http://github.com/neowj/goshell/releases", false},
		{"https://github.com.evil.com/neowj/goshell", false},
		{"https://evil.com/https://github.com/neowj/goshell", false},
		{"https://www.github.com/neowj/goshell/releases", true},
		{"javascript:alert(1)", false},
		{"https://github.com/other/repo", false},
		{"", false},
	}
	for _, c := range cases {
		if got := allowedReleaseURL(c.url); got != c.want {
			t.Errorf("allowedReleaseURL(%q) = %v, want %v", c.url, got, c.want)
		}
	}
}
