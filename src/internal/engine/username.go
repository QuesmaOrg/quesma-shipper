package engine

import (
	"os/user"
	"path"
	"runtime"
	"strings"
)

// UsernameFromStateDir derives the OS user name for the path placeholder, from the resolved state
// directory where possible so redaction and the canonical object key use the same value. Exported
// so doctor previews with the same derivation a real run uses.
func UsernameFromStateDir(stateDir string) string {
	var homeDir, login string
	if u, err := user.Current(); err == nil {
		homeDir, login = u.HomeDir, u.Username
	}
	return usernameFrom(stateDir, homeDir, login)
}

// usernameFrom is UsernameFromStateDir with the current user passed in; an empty login means
// user.Current failed.
func usernameFrom(stateDir, homeDir, login string) string {
	normState := path.Clean(strings.ReplaceAll(stateDir, `\`, "/"))
	// Within the home directory, the name is its last segment, spelled as on disk: that is what the
	// paths being redacted contain. The login can differ (CORP\alice or alice@corp.com with home
	// alice, AliceSmith with home alices, a case change on Windows) and would then match nothing.
	if homeDir != "" && withinHomeDir(normState, homeDir) {
		return path.Base(path.Clean(strings.ReplaceAll(homeDir, `\`, "/")))
	}
	// Synthetic or non-local home-shaped path: prefer the segment immediately before a standard
	// state root (.local, Library, AppData) so nested homes like /home/corp/alice yield "alice".
	segments := strings.Split(normState, "/")
	for i, seg := range segments {
		if (seg == "Users" || seg == "home") && i+1 < len(segments) {
			for j := i + 2; j < len(segments); j++ {
				if segments[j] == ".local" || segments[j] == "Library" || strings.EqualFold(segments[j], "AppData") {
					return segments[j-1]
				}
			}
			return segments[i+1]
		}
	}
	if login != "" {
		return stripDomain(login)
	}
	return ""
}

func withinHomeDir(normState, homeDir string) bool {
	normHome := path.Clean(strings.ReplaceAll(homeDir, `\`, "/"))
	if normHome == "" || normHome == "." || normHome == "/" {
		return false
	}
	if runtime.GOOS == "windows" {
		normState = strings.ToLower(normState)
		normHome = strings.ToLower(normHome)
	}
	return normState == normHome || strings.HasPrefix(normState, normHome+"/")
}

// Windows usernames come as HOST\name; we only care about the name.
func stripDomain(username string) string {
	if _, name, ok := strings.Cut(username, `\`); ok {
		return name
	}
	return username
}
