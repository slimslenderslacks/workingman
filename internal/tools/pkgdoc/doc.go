// Command pkgdoc generates docs/reference/packages.md, the package index for this
// module, from the package comments in each internal package's doc.go.
//
// It runs 'go list -json ./...' for the import graph and file lists, parses
// every package's non-test Go files with go/doc, and writes:
//
//   - a component graph: the component groups (core daemon, channels,
//     post-office, tui/gui, ...) as nodes, the cmd/ binaries as entries, and
//     edges labelled with how many package imports cross them;
//   - a core-daemon graph: the transitive closure of internal/daemon, with
//     every other group collapsed into one boundary node;
//   - a reach matrix of which internal packages each cmd/ binary pulls in;
//   - an index table of every package under internal/ (import path, Role,
//     Group, synopsis, exported interfaces and key exported types);
//   - a Mermaid graph of internal->internal imports, with the cmd/ binaries
//     as entry nodes and packages grouped and styled by Role.
//
// The groups are the Groups table in groups.go, following the grouping in
// docs/research/internal-package-deps.md. A package belongs to the group
// whose longest entry is its path or a parent of it.
//
// The Role comes from a 'Role: daemon|tui|shared|wrapper' line in the package
// comment (see docs/explanation/package-docs.md). A package without a doc.go or a valid
// Role line is listed as TODO rather than failing the run, so the index can be
// generated before every package is documented.
//
// The go list is pinned to GOOS=linux GOARCH=amd64 CGO_ENABLED=0 so the
// output does not depend on the machine that runs it. Packages under
// internal/tools/ (this one included) are build tooling and are left out.
//
// Usage, from the module root:
//
//	go run ./internal/tools/pkgdoc            # writes docs/reference/packages.md
//	go run ./internal/tools/pkgdoc -o -       # writes to stdout
//
// 'task docs' regenerates the file; 'task docs:check' fails if it is stale.
package main
