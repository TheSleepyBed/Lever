//go:build !windows

package browser

// registryBrowserPaths is Windows-only (App Paths); other OSes rely
// on known install dirs + PATH.
func registryBrowserPaths() []string { return nil }
