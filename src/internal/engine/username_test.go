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

// Inside the home directory the folder name wins over the login, which paths need not contain.
func TestUsernameFromHomeDirUsesTheFolderName(t *testing.T) {
	for _, tc := range []struct {
		stateDir, homeDir, login, want string
	}{
		{"/home/alice/.local/state/trajectory-shipper", "/home/alice", "alice@corp.com", "alice"},
		{"/home/corp/alice/.local/state/trajectory-shipper", "/home/corp/alice", `CORP\alice`, "alice"},
		{`C:\Users\alices\AppData\Local\Quesma Shipper`, `C:\Users\alices`, `AzureAD\AliceSmith`, "alices"},
		{"/Users/Alice/Library/Application Support/quesma-shipper", "/Users/Alice", "alice", "Alice"},
		// Outside the home directory: the path's own home segment, then the login.
		{"/home/bob/.local/state/trajectory-shipper", "/home/alice", "alice", "bob"},
		{"/var/lib/quesma-shipper", "/home/alice", `CORP\alice`, "alice"},
		{"/var/lib/quesma-shipper", "", "", ""},
	} {
		if got := usernameFrom(tc.stateDir, tc.homeDir, tc.login); got != tc.want {
			t.Errorf("usernameFrom(%q, %q, %q) = %q, want %q", tc.stateDir, tc.homeDir, tc.login, got, tc.want)
		}
	}
}
