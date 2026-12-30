package area

import "testing"

func TestOf(t *testing.T) {
	rules := []string{"", " Acme ", "shop-api*", "[broken"}
	for _, c := range []struct{ owner, project, want string }{
		{"", "", "unknown"},
		{"acme", "x", "work"},
		{"", "Shop-API-review", "work"},
		{"me", "homelab", "personal"},
		{"", "homelab", "personal"},
	} {
		if got := Of(c.owner, c.project, rules); got != c.want {
			t.Errorf("Of(%q, %q) = %q, want %q", c.owner, c.project, got, c.want)
		}
	}
	if got := Of("", "x", []string{"*"}); got != "work" {
		t.Errorf("star rule: %q", got)
	}
	if got := Of("me", "", []string{"", "  "}); got != "personal" {
		t.Errorf("blank rules: %q", got)
	}
}
