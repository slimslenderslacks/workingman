package main

import "testing"

func TestStepUpAgentEnabled(t *testing.T) {
	up := func() bool { return true }
	down := func() bool { return false }
	for _, tc := range []struct {
		name      string
		mode      workingmanFlag
		acp       bool
		reachable func() bool
		want      bool
	}{
		{"auto with ACP and post-office", workingmanAuto, true, up, true},
		{"auto without post-office", workingmanAuto, true, down, false},
		{"auto without ACP", workingmanAuto, false, up, false},
		{"off wins", workingmanOff, true, up, false},
		{"on without post-office", workingmanOn, true, down, true},
		{"on without ACP", workingmanOn, false, up, false},
	} {
		got, why := stepUpAgentEnabled(tc.mode, tc.acp, tc.reachable)
		if got != tc.want {
			t.Errorf("%s: enabled = %v (%s), want %v", tc.name, got, why, tc.want)
		}
		if why == "" {
			t.Errorf("%s: no reason given", tc.name)
		}
	}
}
