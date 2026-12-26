// Package gui is the web GUI's static bundle, embedded in the orch binary and
// served by the daemon's HTTP API on every path outside /api/.
//
// Role: daemon
//
// The bundle is a small vanilla JS/CSS app under web/, checked in and
// embedded with embed.FS, so `go build` stays the only build step: there is
// no npm step and nothing is fetched at run time. [Handler] serves the files
// by name and index.html (Cache-Control: no-store) for "/" and every other
// path, so the app's routes (/login, /projects/{id}, ...) survive a reload; a
// missing asset (.js, .css, ...) is a 404, and a method other than GET or
// HEAD is a 405 in the API's JSON error shape. The bundle needs no
// credentials: the data it shows comes from the API, which does.
//
// The handler does no checks of its own. internal/api's server mounts it as
// [api.Config.Web] behind its guard, which applies the Host allowlist and
// sets the headers every response carries, the GUI's CSP (default-src 'self',
// no inline script) included. The bundle must therefore load nothing from
// another origin and run no inline script; the tests check that, and run the
// bundle's own JS tests (testdata/*_test.js, over a fake DOM in
// testdata/fakedom.js) under node when it is installed.
//
// # Key types
//
//   - [Handler] — the bundle's http.Handler, for [api.Config.Web].
//
// # Collaborators
//
// No internal imports. Used only by cmd/orch, which sets
// [api.Config.Web] to [Handler] when the daemon runs the API, so the daemon
// and the API's clients (internal/tui, internal/conciergetui, `orch
// gui-login`, `orch status --api`) do not link the bundle. See
// docs/proposals/workingman-gui.md §A.6.3 for the browser threat model.
package gui
