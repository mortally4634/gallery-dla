package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
)

func defaultBrowserID() string {
	home, _ := os.UserHomeDir()
	plist := filepath.Join(home, "Library/Preferences/com.apple.LaunchServices/com.apple.launchservices.secure.plist")
	out, err := exec.Command("plutil", "-extract", "LSHandlers", "json", "-o", "-", plist).Output()
	if err == nil {
		var handlers []struct {
			Scheme string `json:"LSHandlerURLScheme"`
			Role   string `json:"LSHandlerRoleAll"`
		}
		if json.Unmarshal(out, &handlers) == nil {
			for _, h := range handlers {
				if h.Scheme == "https" && h.Role != "" {
					return h.Role
				}
			}
		}
	}
	return "com.apple.safari" // never changed from the system default
}
