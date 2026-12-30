package main

import "testing"

func TestGithubIssueAgentEnabled(t *testing.T) {
	repos := []string{"acme/widgets"}
	for _, tc := range []struct {
		name    string
		mode    workingmanFlag
		acp     bool
		repos   []string
		gateway bool
		want    bool
	}{
		{"auto with repos, ACP and gateway", workingmanAuto, true, repos, true, true},
		{"auto without repos", workingmanAuto, true, nil, true, false},
		{"auto without ACP", workingmanAuto, false, repos, true, false},
		{"auto without gateway", workingmanAuto, true, repos, false, false},
		{"off wins", workingmanOff, true, repos, true, false},
		{"on without gateway", workingmanOn, true, repos, false, true},
		{"on without repos", workingmanOn, true, nil, true, false},
		{"on without ACP", workingmanOn, false, repos, true, false},
	} {
		got, why := githubIssueAgentEnabled(tc.mode, tc.acp, tc.repos, tc.gateway)
		if got != tc.want {
			t.Errorf("%s: enabled = %v (%s), want %v", tc.name, got, why, tc.want)
		}
		if why == "" {
			t.Errorf("%s: no reason given", tc.name)
		}
	}
}

func TestGithubIssueRepos(t *testing.T) {
	got, err := githubIssueRepos("acme/widgets, acme/gadgets")
	if err != nil || len(got) != 2 || got[1] != "acme/gadgets" {
		t.Errorf("githubIssueRepos = %v, %v", got, err)
	}
	if got, err := githubIssueRepos(""); err != nil || len(got) != 0 {
		t.Errorf("empty = %v, %v", got, err)
	}
	if _, err := githubIssueRepos("acme"); err == nil {
		t.Error("accepted a repo without an owner")
	}
}
