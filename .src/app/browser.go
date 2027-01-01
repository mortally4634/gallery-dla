package main

import "strings"

// Names as used by gallery-dl, most specific first: LibreWolf's identifier
// also contains "wolf", Chromium's also starts like Chrome's, and so on.
var browserNames = []struct{ id, name string }{
	{"librewolf", "librewolf"}, {"floorp", "floorp"}, {"zen", "zen"},
	{"firefox", "firefox"}, {"brave", "brave"}, {"vivaldi", "vivaldi"},
	{"opera", "opera"}, {"msedge", "edge"}, {"edgemac", "edge"}, {"edge", "edge"},
	{"thorium", "thorium"}, {"chromium", "chromium"}, {"chrome", "chrome"},
	{"safari", "safari"}, {"kagi", "orion"}, {"orion", "orion"},
}

// matchBrowser maps a desktop file, bundle ID or ProgId to a browser name.
func matchBrowser(id string) string {
	id = strings.ToLower(id)
	for _, b := range browserNames {
		if strings.Contains(id, b.id) {
			return b.name
		}
	}
	return ""
}

func supportedBrowser(name string) bool {
	name, _, _ = strings.Cut(name, ":")
	for _, b := range browserNames {
		if b.name == name {
			return true
		}
	}
	return false
}

// defaultBrowser returns the system's default browser and its raw
// identifier. The name is empty if the browser is unknown or unsupported.
func defaultBrowser() (name, id string) {
	id = defaultBrowserID()
	return matchBrowser(id), id
}
