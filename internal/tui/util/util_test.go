package util

import "testing"

func TestPlainKeycaps(t *testing.T) {
	cases := map[string]string{
		"3️⃣ úkoly":         "3 úkoly",
		"#⃣ and *️":         "# and *",
		"\x1b[1m1️⃣\x1b[0m": "\x1b[1m1\x1b[0m",
		"❤️ stays":          "❤️ stays",
		"plain 123 #*":      "plain 123 #*",
	}
	for in, want := range cases {
		if got := PlainKeycaps(in); got != want {
			t.Errorf("PlainKeycaps(%q) = %q, want %q", in, got, want)
		}
	}
}
