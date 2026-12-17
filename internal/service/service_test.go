package service

import "testing"

func TestPlistPath(t *testing.T) {
	if got := PlistPath("/home/u"); got != "/home/u/Library/LaunchAgents/com.workingman.orch.plist" {
		t.Fatal(got)
	}
}
