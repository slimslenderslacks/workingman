package service

import "path/filepath"

// Label is the launchd label of the retired `orch service install` agent and
// its plist's base name.
const Label = "com.workingman.orch"

// BrewLabels are the launchd labels `brew services` gives the workingman
// formula's service: the current one, then the one older Homebrew releases
// use.
var BrewLabels = []string{"sh.brew.workingman", "homebrew.mxcl.workingman"}

// PlistPath is where the retired LaunchAgent lives under home.
func PlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
}
