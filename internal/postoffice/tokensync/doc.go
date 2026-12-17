// Package tokensync keeps the post-office bearer token in the
// standalone-codemode vault in step with the copy on disk
// (~/.workingman/post-office/token), so the gateway's post-office catalog
// entry, which sends ${post_office_token}, holds the token post-office checks.
//
// Role: shared
//
// [Sync] writes the disk token to the vault at
// onepassword.PostOfficeTokenKey (mcp/post-office/post_office_token) through
// a [Secrets] (an onepassword.Vault, [OpenVault]):
//
//   - missing from the vault: it is written (a first-time copy) and
//     post-office is not restarted — the running process already uses the
//     disk token;
//   - equal to the disk token: nothing is written and nothing restarted, so
//     re-running setup is safe;
//   - different (the disk token was rotated): the vault is updated and
//     post-office restarted with the [Restarter], so the process and the
//     gateway agree on the new token.
//
// [LaunchdRestarter] restarts post-office with `launchctl kickstart -k`
// under whichever launchd agent runs it: the Homebrew service (`brew
// services start workingman`, whose workingman-service job runs post-office
// beside the daemon, so the daemon restarts too), labelled
// sh.brew.workingman, or homebrew.mxcl.workingman by older Homebrew, or a
// com.workingman.post-office agent left by the retired checkout plist. When none
// is loaded, or off macOS, it restarts nothing and says so.
//
// Errors name the vault and key, never the token.
//
// # Collaborators
//
// Used by cmd/orch (`orch setup`) and cmd/post-office (`post-office setup`);
// uses internal/onepassword for the vault.
package tokensync
