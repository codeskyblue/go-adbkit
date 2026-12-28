package tcpusb

import "testing"

func TestNextPayloadSize(t *testing.T) {
	tests := []struct {
		name    string
		current uint32
		maximum uint32
		want    uint32
	}{
		{"doubles", 64 << 10, 1 << 20, 128 << 10},
		{"clamps", 128 << 10, 200000, 200000},
		{"at-limit", 200000, 200000, 200000},
		{"grows-from-small", 4096, 1 << 20, 8192},
		{"at-maximum", 1 << 20, 1 << 20, 1 << 20},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := nextPayloadSize(tc.current, tc.maximum); got != tc.want {
				t.Fatalf("nextPayloadSize(%d, %d) = %d, want %d", tc.current, tc.maximum, got, tc.want)
			}
		})
	}
}
