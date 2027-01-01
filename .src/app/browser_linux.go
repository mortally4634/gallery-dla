package main

import (
	"os"
	"os/exec"
	"strings"
)

func defaultBrowserID() string {
	for _, args := range [][]string{
		{"xdg-settings", "get", "default-web-browser"},
		{"xdg-mime", "query", "default", "x-scheme-handler/https"},
	} {
		if out, err := exec.Command(args[0], args[1:]...).Output(); err == nil {
			if id := strings.TrimSpace(string(out)); id != "" {
				return id
			}
		}
	}
	return os.Getenv("BROWSER")
}
