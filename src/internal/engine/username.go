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
	normState := path.Clean(strings.ReplaceAll(stateDir, `\`, "/"))
	u, err := user.Current()
	if err == nil && u.HomeDir != "" && withinHomeDir(normState, u.HomeDir) {
		return stripDomain(u.Username)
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
	if err == nil {
		return stripDomain(u.Username)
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
