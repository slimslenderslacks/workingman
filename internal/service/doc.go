// Package service names the launchd jobs workingman runs under on macOS.
//
// Role: daemon
//
// There is one way to run the daemon under launchd: the Homebrew formula's
// service (`brew services start workingman`, a job in [BrewLabels]), which runs
// workingman-service (service.sh). That one foreground process owns the
// private ssh-agent, post-office and `orch daemon`; see
// docs/how-to/run-as-service.md.
//
// `orch service install` used to write a second LaunchAgent, [Label]
// (com.workingman.orch), running `orch daemon` directly with no private
// ssh-agent. It is retired; [PlistPath] is where such a leftover plist
// lives, so `orch service status` can report it and `orch service
// uninstall` remove it.
//
// # Collaborators
//
// No internal imports. Consumed by cmd/orch.
package service
