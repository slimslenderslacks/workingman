// Package launchconfig reads and writes daemon.yaml, the per-laptop settings
// the orch daemon's launch script needs before orch itself starts.
//
// Role: shared (orch setup writes it; the launch script reads it through
// `orch setup --print-env`)
//
// The daemon runs under launchd (`brew services start workingman`), which
// gives it no login shell and no inline environment, so what used to differ
// between start-okta.sh and start-personal.sh lives in one file instead:
//
//	~/.workingman/daemon.yaml     # mode 0600, written by `orch setup`
//	  ssh_key_ref: op://<vault>/SSH github/private key?ssh-format=openssh
//	  ssh_atko_key_ref: op://<vault>/SSH github okta/private key?ssh-format=openssh  # or none
//	  extra_ca_certs: /Users/<me>/.workingman/extra-ca.pem
//	  github_repos: [acme/widgets, acme/gadgets]   # tracked by the GitHub-issue agent
//
// The values are 1Password references, paths and repository names, never key material, so
// nothing in the file is secret; it is 0600 anyway. Every field is optional.
//
// # Shell contract
//
// Scripts must not parse the YAML themselves. [Config.WriteEnv] (behind
// `orch setup --print-env`) prints one `export NAME='value'` line per set
// field, values single-quoted for POSIX sh, so a script runs
//
//	eval "$(orch setup --print-env)"
//
// The variables are [EnvSSHKeyRef], [EnvSSHAtkoKeyRef], [EnvExtraCACerts]
// and [EnvGitHubRepos] (comma-separated), the names ssh-agent-helper.sh and
// orch already read. Unset fields print
// nothing, so the script's own defaults or errors apply. [Load] validates
// every value (see [ValidateRef]) and rejects unknown keys, so a value that
// reaches the shell is always a well-formed reference or an absolute path.
//
// # Key types
//
//   - [Config] — the file's contents; [Load], [Save], [Path].
//   - [ValidateRef], [ValidateRepos] — the op:// and owner/name shape checks
//     `orch setup` applies to its flags; [SplitRepos] parses the env form.
//
// # Collaborators
//
// No internal imports (it uses only yaml.v3). Used by cmd/orch (setup.go).
package launchconfig
