package bot

import "testing"

func TestStripLinks(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"https://vt.tiktok.com/ZSabc/", ""},
		{"смотри https://vt.tiktok.com/ZSabc/ вот", "смотри вот"},
		{"тут www.example.com/foo и текст", "тут и текст"},
		{"без ссылок нормальный текст", "без ссылок нормальный текст"},
	}
	for _, tc := range cases {
		if got := stripLinks(tc.in); got != tc.want {
			t.Errorf("stripLinks(%q) = %q, хотим %q", tc.in, got, tc.want)
		}
	}
}
