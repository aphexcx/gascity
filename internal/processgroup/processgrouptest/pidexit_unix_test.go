//go:build !windows

package processgrouptest

import "testing"

func TestLinuxProcessExited(t *testing.T) {
	for _, tc := range []struct {
		stat string
		want bool
	}{
		{"42 (sleep) Z 1 42", true},
		{"42 (name with ) parens) X 1 42", true},
		{"42 (sleep) x 1 42", true},
		{"42 (name) Z inside) S 1 42", false},
		{"42 (sleep) R 1 42", false},
		{"42 (sleep) T 1 42", false},
		{"42 (sleep)", false},
		{"", false},
	} {
		if got := linuxProcessExited(tc.stat); got != tc.want {
			t.Errorf("linuxProcessExited(%q) = %v, want %v", tc.stat, got, tc.want)
		}
	}
}
