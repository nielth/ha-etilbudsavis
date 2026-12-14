package ha

import "testing"

func TestParseItem(t *testing.T) {
	cases := []struct {
		in, name string
		qty      float64
		unit     string
	}{
		{"Melk 2 l", "Melk", 2, "l"},
		{"2 kg poteter", "Poteter", 2, "kg"},
		{"Egg 12", "Egg", 12, "stk"},
		{"Kyllingfilet 1,5 kg", "Kyllingfilet", 1.5, "kg"},
		{"Pepsi Max", "Pepsi Max", 0, ""},
		{"Coca-Cola 1.5 liter", "Coca-Cola", 1.5, "l"},
		{"Tacokrydder 3 poser", "Tacokrydder 3 poser", 0, ""},
	}
	for _, c := range cases {
		n, q, u := ParseItem(c.in)
		if n != c.name || q != c.qty || u != c.unit {
			t.Errorf("%q: got %q %v %q", c.in, n, q, u)
		}
	}
}
