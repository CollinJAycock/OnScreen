package v1

import "testing"

func TestNodeHost(t *testing.T) {
	for _, c := range []struct{ configured, listen, want string }{
		{"10.0.0.5", ":7070", "10.0.0.5:7070"},
		{"10.0.0.5:9000", ":7070", "10.0.0.5:9000"},
		{"node-a.lan", "0.0.0.0:8080", "node-a.lan:8080"},
		{"fd00::5", ":7070", "[fd00::5]:7070"},
		{"[fd00::5]:1234", "", "[fd00::5]:1234"},
	} {
		if got := NodeHost(c.configured, c.listen); got != c.want {
			t.Errorf("%q listening on %q: %q, want %q", c.configured, c.listen, got, c.want)
		}
	}
}
