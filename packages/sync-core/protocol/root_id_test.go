package protocol

import "testing"

func TestNormalizeRootID(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		expect string
	}{
		{name: "empty uses default", input: "", expect: DefaultRootID},
		{name: "explicit ID is preserved", input: "workspace-1", expect: "workspace-1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeRootID(tt.input); got != tt.expect {
				t.Errorf("NormalizeRootID(%q) = %q, want %q", tt.input, got, tt.expect)
			}
		})
	}
}
