package main

import (
	"fmt"

	"github.com/slimslenderslacks/work/internal/launchconfig"
)

// githubIssueRepos parses and validates the tracked repositories: the
// comma-separated --github-repos value (default $WORKINGMAN_GITHUB_REPOS,
// which the launch script fills from daemon.yaml's github_repos).
func githubIssueRepos(s string) ([]string, error) {
	repos := launchconfig.SplitRepos(s)
	if err := launchconfig.ValidateRepos(repos); err != nil {
		return nil, fmt.Errorf("--github-repos: %w", err)
	}
	return repos, nil
}

// githubIssueAgentEnabled decides whether the daemon runs the GitHub-issue
// agent, and says why (for the audit log). It takes the same auto/on/off flag
// type as --workingman-agent. auto turns it on only when there are tracked
// repositories (repos), agents run over ACP (acp) and an MCP gateway is
// configured (gateway): the agent's tools are the gateway's github and
// post-office servers, and with nothing to watch there is nothing to do. on
// forces it, but still needs ACP and at least one repository.
func githubIssueAgentEnabled(mode workingmanFlag, acp bool, repos []string, gateway bool) (bool, string) {
	switch mode {
	case workingmanOff:
		return false, "--github-issue-agent=off"
	case workingmanOn:
		switch {
		case !acp:
			return false, "--github-issue-agent needs --acp-image"
		case len(repos) == 0:
			return false, "--github-issue-agent needs tracked repositories (--github-repos or github_repos in daemon.yaml: orch setup --github-repos)"
		}
		return true, "--github-issue-agent"
	}
	switch {
	case len(repos) == 0:
		return false, "auto: no tracked repositories (daemon.yaml github_repos)"
	case !acp:
		return false, "auto: no --acp-image"
	case !gateway:
		return false, "auto: no --mcp-gateway-url / WORKINGMAN_MCP_GATEWAY_URL, so no github MCP server"
	}
	return true, "auto: tracked repositories configured and ACP agents and the MCP gateway on"
}
