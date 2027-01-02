// Package version is the single source of truth for the Lever
// release version (M14/v0.40 cleanup). Everything that reports or
// stamps a version — /api/system, backup manifests, the CLI
// -version flag — reads Version from here; the human-facing copies
// (README, package.json, release workflow, package script) are
// pinned to it by TestVersionCopiesInSync in this package, so the
// copies cannot drift again the way v0.30/v0.31/1.0.0-integration
// did.
package version

// Version is the current release version, v-prefixed.
const Version = "v0.41"

// Semver is Version without the v prefix, for package.json-style
// consumers ("0.41.0").
const Semver = "0.41.0"
