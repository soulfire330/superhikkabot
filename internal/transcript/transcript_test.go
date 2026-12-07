package transcript

import "testing"

func TestCleanRemovesDimaTorzok(t *testing.T) {
	cases := map[string]string{
		"Субтитры сделал DimaTorzok":              "",
		"привет\nСубтитры сделал DimaTorzok\nмир": "привет\nмир",
		"Субтитры создавал Dima Torzok.\nтекст":   "текст",
		"Субтитры сделал Дима Торжок\nещё текст":  "ещё текст",
		"DimaTorzok": "",
		"обычная речь про субтитры и монтаж остаётся": "обычная речь про субтитры и монтаж остаётся",
	}

	for input, want := range cases {
		if got := Clean(input); got != want {
			t.Errorf("Clean(%q) = %q, хотим %q", input, got, want)
		}
	}
}
