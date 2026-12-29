// Package toolchain defines the per-repo toolchain file,
// .workingman-toolchain.yaml, that lists the nixpkgs packages a repo needs.
//
// Role: shared (daemon and TUI)
//
// A repo keeps the file at its root. It names an optional nixpkgs pin and a
// list of nixpkgs attribute names. [Load] reads it (a missing file is an empty
// [Spec]), [AppendPackages] adds packages and rewrites it deterministically
// while keeping comments, and [Merge] unions the specs of a workspace's repos
// into one. [Spec.Canonical] and [Spec.Digest] give a stable form and hash, so
// the same set of packages and pin always identifies the same toolchain.
//
// Attribute names and the pin are validated because they end up on a build
// command line: anything with shell metacharacters is rejected. The format is
// documented in docs/reference/toolchain-file.md.
//
// # Key types
//
//   - [Spec] — the parsed file: nixpkgs pin and packages.
//
// # Collaborators
//
// No internal imports; uses gopkg.in/yaml.v3.
package toolchain
