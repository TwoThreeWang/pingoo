package agent

import "testing"

func TestFactLinesLookup(t *testing.T) {
	lines := factLines{
		{prompt: "first"},
		{prompt: "second"},
		{prompt: "third"},
	}
	for _, tc := range []struct {
		ref  string
		want string
	}{
		{"E1", "first"},
		{"e2", "second"},
		{"[E3]", "third"},
		{" E3 重要说明 ", "third"},
		{"E0", ""},
		{"E4", ""},
		{"invalid", ""},
	} {
		got := lines.lookup(tc.ref)
		if tc.want == "" {
			if got != nil {
				t.Fatalf("lookup(%q) = %+v, want nil", tc.ref, got)
			}
			continue
		}
		if got == nil || got.prompt != tc.want {
			t.Fatalf("lookup(%q) = %+v, want %q", tc.ref, got, tc.want)
		}
	}
}
