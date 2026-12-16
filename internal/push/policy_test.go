package push

import "testing"

func TestWantsPush(t *testing.T) {
	cases := []struct {
		name      string
		mode      string
		isDirect  bool
		mentioned bool
		want      bool
	}{
		{"default mode pushes a plain DM", "mentions", true, false, true},
		{"default mode ignores plain channel message", "mentions", false, false, false},
		{"default mode pushes channel mention", "mentions", false, true, true},
		{"directs pushes DM", "directs", true, false, true},
		{"directs ignores channel mention", "directs", false, true, false},
		{"all pushes channel message", "all", false, false, true},
		{"never silences DM", "never", true, true, false},
		{"never silences all", "never", false, false, false},
	}
	for _, c := range cases {
		if got := WantsPush(c.mode, c.isDirect, c.mentioned); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
