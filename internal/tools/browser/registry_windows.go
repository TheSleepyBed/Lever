//go:build windows

package browser

import (
	"strings"

	"golang.org/x/sys/windows/registry"
)

// registryBrowserPaths reads the App Paths registration Edge/Chrome
// installers write, which stays correct for non-standard install
// locations where the Program Files guesses miss.
func registryBrowserPaths() []string {
	var paths []string
	for _, exe := range []string{"msedge.exe", "chrome.exe"} {
		for _, root := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
			for _, prefix := range []string{
				`SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\`,
				`SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\App Paths\`,
			} {
				k, err := registry.OpenKey(root, prefix+exe, registry.QUERY_VALUE)
				if err != nil {
					continue
				}
				v, _, err := k.GetStringValue("")
				k.Close()
				if err == nil {
					if v = strings.Trim(strings.TrimSpace(v), `"`); v != "" {
						paths = append(paths, v)
					}
				}
			}
		}
	}
	return paths
}
