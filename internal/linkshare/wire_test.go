package linkshare

import "testing"

func TestValues(t *testing.T) {
	for in, want := range map[string]int{
		`{}`:                             2,
		`{"items":[{},{"a":{}}]}`:        7,
		`{"a":"{[,","b":"\"{\\","c":{}}`: 5,
		`"unclosed ,`:                    1,
		`"\\",{`:                         3,
		`[0,0,0]`:                        4,
	} {
		if got := values([]byte(in)); got != want {
			t.Errorf("%s: %d, want %d", in, got, want)
		}
	}
}
