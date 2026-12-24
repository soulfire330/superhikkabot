package honcho

import "testing"

func TestLookupNormalizedNames(t *testing.T) {
	c := &chatMemory{names: map[string]peerInfo{
		"8885882980": {name: "kyo!", username: "copeambassador"},
		"89736347":   {name: "Le", username: "notepadplus"},
		"999616308":  {name: "Levi"},
	}}
	cases := map[string]string{
		"kyo":              "8885882980",
		"Kyo":              "8885882980",
		"kyo!":             "8885882980",
		"@copeambassador":  "8885882980",
		"copeambassador":   "8885882980",
		"Le":               "89736347",
		"levi":             "999616308",
		"L":                "",
		"unknown":          "",
	}
	for input, want := range cases {
		if got := c.lookup(input); got != want {
			t.Errorf("lookup(%q) = %q, хотим %q", input, got, want)
		}
	}
}
