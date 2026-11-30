package web

import "testing"

func TestTitle(t *testing.T) {
	f, ok := funcs["title"].(func(...any) string)
	if !ok {
		t.Fatal("title func is not registered")
	}
	cases := []struct {
		parts []any
		want  string
	}{
		{nil, ""},
		{[]any{"Weave"}, "Weave"},
		{[]any{"Metis", "Public Software Projects"}, "Metis - Public Software Projects"},
		{[]any{"", "Public Software Projects"}, "Public Software Projects"},
		{[]any{"  Metis  ", "  Public Software Projects "}, "Metis - Public Software Projects"},
		{[]any{"Metis", "", "Public Software Projects"}, "Metis - Public Software Projects"},
		{[]any{"Fix A - B", "Project"}, "Fix A - B - Project"},
	}
	for _, tc := range cases {
		if got := f(tc.parts...); got != tc.want {
			t.Errorf("title(%v) = %q, want %q", tc.parts, got, tc.want)
		}
	}
}
