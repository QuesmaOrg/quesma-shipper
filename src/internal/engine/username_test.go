package engine

import "testing"

func TestUsernameFromStateDirHandlesNestedHomes(t *testing.T) {
	for _, tc := range []struct {
		stateDir, want string
	}{
		{"/home/corp/alice/.local/state/trajectory-shipper", "alice"},
		{"/home/org/dept/bob/.local/state/trajectory-shipper", "bob"},
		{"/Users/alice/Library/Application Support/quesma-shipper", "alice"},
		{`C:\Users\corp\carol\AppData\Local\Quesma Shipper`, "carol"},
		{"/home/dave/state", "dave"},
	} {
		if got := UsernameFromStateDir(tc.stateDir); got != tc.want {
			t.Errorf("UsernameFromStateDir(%q) = %q, want %q", tc.stateDir, got, tc.want)
		}
	}
}
