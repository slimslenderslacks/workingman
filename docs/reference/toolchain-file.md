# Toolchain file

Each repo may carry a `.workingman-toolchain.yaml` at its root that lists the
nixpkgs packages its work needs. It is read and written by
`internal/toolchain`.

```yaml
# Tools for building and testing this repo.
nixpkgs: nixos-24.11   # optional pin
packages:
  - go_1_23
  - nodejs_22
  - ripgrep
```

## Fields

| Field      | Type            | Meaning |
|------------|-----------------|---------|
| `nixpkgs`  | string, optional | Pin for nixpkgs: a channel name (`nixos-24.11`, `nixpkgs-unstable`) or a commit hash. Empty or absent means "no pin". |
| `packages` | list of strings  | nixpkgs attribute names. Order does not matter. |

Unknown fields are an error. A missing file is an empty spec, not an error.

## Validation

Names and the pin end up on a build command line, so they are checked
strictly and the file is rejected if any fails.

- A package is one or more identifiers separated by single dots
  (`python3Packages.numpy`). An identifier starts with a letter or `_` and
  then holds letters, digits, `_`, `-`, `+` or `'`.
- The pin starts with a letter or digit and then holds letters, digits, `.`,
  `_` or `-`.
- Whitespace, quotes other than `'`, `;`, `|`, `&`, `$`, backticks, `<`, `>`,
  `(`, `)`, `*`, `\`, `/`, a leading `-` and empty strings are all rejected.

## Rewriting

`AppendPackages(repoDir, pkgs...)` adds packages and rewrites the file with
`packages` sorted and deduplicated, so the result does not depend on the order
of calls. It creates the file if absent. Comments are kept, and a comment on a
list entry moves with that entry when the list is sorted. Formatting is
normalized (block-style list, two-space indent), so a flow list
`[b, a]` becomes a block list. Invalid names, or an existing file that does
not parse, leave the file untouched. The write is a temp file plus rename.

## Merging a workspace

`Merge(specs...)` combines the specs of a workspace's repos:

- `packages` is the sorted union.
- `nixpkgs` is the one pin that any spec sets. If two specs set different
  non-empty pins, Merge returns an error wrapping `ErrPinConflict`: choosing
  one repo's pin over another would change what the other builds against.

## Digest

`Spec.Canonical()` is the text `nixpkgs=<pin>` followed by one
`package=<name>` line per package, sorted and deduplicated, each line ending
in a newline. `Spec.Digest()` is the lowercase hex sha256 of that text. The
same pin and set of packages always produce the same digest, whatever the
file's order, comments or formatting.
