//go:build !windows

package processgrouptest

import "testing"

func TestParsePSStateRequiresControlRow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		output  string
		state   string
		wantErr bool
	}{
		{"absent", "  10 S+\n", "", false},
		{"running", "  20 R+\n  10 S\n", "R", false},
		{"zombie", "  10 S\n  20 Z+\n", "Z", false},
		{"empty", "", "", true},
		{"missing control", "20 S\n", "", true},
		{"partial", "10 S\n20\n", "", true},
		{"invalid pid", "10 S\nbad Z\n", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, exists, err := parsePSState([]byte(tc.output), 20, 10)
			if (err != nil) != tc.wantErr || state != tc.state || exists != (tc.state != "") {
				t.Fatalf("got state %q, exists %t, err %v, want state %q, error %t", state, exists, err, tc.state, tc.wantErr)
			}
		})
	}
}
