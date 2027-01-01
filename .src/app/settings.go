package main

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// setting is one option, available in the prompt and as --key VALUE.
type setting struct {
	group   string
	key     string
	def     string
	choices string // space separated, empty for free text
	check   *regexp.Regexp
	help    string
	flag    string // gallery-dl option receiving the value
}

var (
	reNum   = regexp.MustCompile(`^\d+$`)
	reSize  = regexp.MustCompile(`(?i)^\d+(\.\d+)?\s*[kmgt]?i?b?$`)
	reRate  = regexp.MustCompile(`(?i)^\d+(\.\d+)?\s*[kmgt]?i?b?(-\d+(\.\d+)?\s*[kmgt]?i?b?)?$`)
	reRange = regexp.MustCompile(`^-?\d+([-:]\d*)*(,\s*-?\d+([-:]\d*)*)*$`)
	reSecs  = regexp.MustCompile(`^\d+(\.\d+)?(-\d+(\.\d+)?)?$`)
	reDate  = regexp.MustCompile(`^\d{4}(-\d\d(-\d\d)?)?([T ]\d\d:\d\d(:\d\d)?)?$`)
)

var settings = []setting{
	{"Saving", "mode", "full", "full page media", nil, "full: page and media, page: page only, media: media only", ""},
	{"Saving", "folder", ".", "", nil, "where saves go, normally the current folder", ""},
	{"Saving", "scripts", "off", "off on", nil, "keep JavaScript in the offline copy", ""},
	{"Saving", "linked", "off", "off on", nil, "also save images, videos, PDFs... the page links to", ""},
	{"Saving", "page-max", "", "", reSize, "skip page files larger than this, e.g. 50M", ""},
	{"Saving", "refetch", "off", "off on", nil, "download again even if saved before", ""},

	{"Reading", "theme", "auto", "auto dark light", nil, "colours of the posts page, auto follows your system", ""},
	{"Reading", "order", "site", "site newest oldest", nil, "order of posts on that page", ""},
	{"Reading", "per-page", "500", "", reNum, "split it after this many posts, 0 for never", ""},
	{"Reading", "export", "off", "off txt csv all", nil, "also write all posts to posts.txt or posts.csv", ""},

	{"Media", "range", "", "", reRange, "which files, e.g. 1-20 or 1,5,8-", "--range"},
	{"Media", "posts", "", "", reRange, "which posts, e.g. 1-10", "--post-range"},
	{"Media", "types", "", "", nil, "only these file types, e.g. jpg,png,mp4", ""},
	{"Media", "after", "", "", reDate, "only posts after this date, e.g. 2026-01-31", "--date-after"},
	{"Media", "before", "", "", reDate, "only posts before this date", "--date-before"},
	{"Media", "min-size", "", "", reSize, "skip smaller files, e.g. 100k", "--filesize-min"},
	{"Media", "max-size", "", "", reSize, "skip larger files, e.g. 500M", "--filesize-max"},
	{"Media", "tags", "", "", nil, "only posts with these tags", "--tags-whitelist"},
	{"Media", "no-tags", "", "", nil, "skip posts with these tags", "--tags-blacklist"},
	{"Media", "filter", "", "", nil, "gallery-dl filter expression", ""},
	{"Media", "lossless", "on", "on full off", nil, "on: images to .png, videos to .mkv without re-encoding them, full: videos to FFV1 (huge)", ""},
	{"Media", "names", "original", "", nil, "original, site for gallery-dl's own names, or a pattern like {id}.{extension}", "--filename"},
	{"Media", "replies", "off", "off on", nil, "also save other people's replies to a post (X, Bluesky)", ""},
	{"Media", "video", "auto", "auto on off", nil, "yt-dlp: auto for known video sites, on for any site", ""},
	{"Media", "ugoira", "mkv", "mkv off webm mp4 gif", nil, "Pixiv animations, mkv: all original frames unchanged, off: a .zip of smaller ones", ""},
	{"Media", "metadata", "on", "on off", nil, "write a .json for every media file to Metadata/", ""},
	{"Media", "info", "off", "off on", nil, "write gallery info to Metadata/", ""},
	{"Media", "tag-files", "off", "off on", nil, "write tags to .txt files in Metadata/", ""},
	{"Media", "pack", "off", "off zip cbz", nil, "pack media into an archive file", ""},

	{"Feeds", "text-posts", "on", "on off", nil, "keep posts without media (X, Bluesky, Mastodon)", ""},
	{"Feeds", "reposts", "off", "off on", nil, "keep what an account reposted", ""},
	{"Feeds", "own-replies", "self", "self all none", nil, "an account's replies: self for its own threads only, all, none", ""},
	{"Feeds", "quoted", "off", "off on", nil, "keep the posts a feed quotes (a single post always keeps them)", ""},
	{"Feeds", "stop-after", "0", "", reNum, "stop after this many posts in a row you already have, 0 for never", ""},

	{"Login", "browser", "auto", "", nil, "cookies from: auto, none, or a browser name", ""},
	{"Login", "cookies", "", "", nil, "use a cookies.txt file instead", ""},
	{"Login", "username", "", "", nil, "account name for this site", ""},
	{"Login", "password", "", "", nil, "", ""},

	{"Network", "tor", "auto", "auto always never", nil, "auto: only for .onion links", ""},
	{"Network", "tor-port", "", "", reNum, "Tor SOCKS port, if not 9050 or 9150", ""},
	{"Network", "proxy", "", "", nil, "e.g. socks5://127.0.0.1:1080", "--proxy"},
	{"Network", "threads", "16", "", reNum, "page files at the same time", ""},
	{"Network", "media-threads", "auto", "", regexp.MustCompile(`^(auto|\d+)$`), "media files at the same time, auto suits the site", ""},
	{"Network", "speed", "", "", reRate, "media speed limit, e.g. 2M", "--limit-rate"},
	{"Network", "retries", "4", "", reNum, "tries after a failed download", "--retries"},
	{"Network", "patience", "60", "", reNum, "minutes to wait for a site that limits requests or is out of reach, 0 for not at all", ""},
	{"Network", "timeout", "30", "", reNum, "seconds to wait for an answer", "--http-timeout"},
	{"Network", "wait", "", "", reSecs, "seconds between media files, e.g. 1 or 2-5", "--sleep"},
	{"Network", "wait-requests", "", "", reSecs, "seconds between gallery requests, 1.5 on X unless set", "--sleep-request"},
	{"Network", "agent", "", "", nil, "browser name sent to sites", "--user-agent"},
	{"Network", "ip", "auto", "auto 4 6", nil, "force IPv4 or IPv6", ""},
	{"Network", "check-cert", "on", "on off", nil, "check HTTPS certificates", ""},

	{"Other", "config", "on", "on off", nil, "use your gallery-dl config file, if any", ""},
	{"Other", "ask", "on", "on off", nil, "ask what to keep when an X or Bluesky feed is entered", ""},
	{"Other", "output", "verbose", "quiet normal verbose debug", nil, "how much to print, verbose: every step, debug: also what gallery-dl does inside", ""},
	{"Other", "extra", "", "", nil, "more gallery-dl options, as typed on its command line", ""},
}

// gallery-dl options that map to a setting, because the page saver has to
// follow them as well.
var aliases = map[string]string{
	"-d": "folder", "--destination": "folder", "-D": "folder", "--directory": "folder",
	"-R": "retries", "--http-timeout": "timeout", "-a": "agent", "--user-agent": "agent",
	"-r": "speed", "--limit-rate": "speed", "-u": "username", "-p": "password",
	"-C": "cookies", "--cookies-from-browser": "browser", "--post-range": "posts",
	"--date-after": "after", "--date-before": "before", "--filesize-min": "min-size",
	"--filesize-max": "max-size", "--tags-whitelist": "tags", "--tags-blacklist": "no-tags",
	"--file-filter": "filter", "--filter": "filter", "--file-range": "range", "--sleep": "wait", "--sleep-request": "wait-requests",
	"-f": "names", "--filename": "names",
}

func findSetting(key string) *setting {
	for i := range settings {
		if settings[i].key == key {
			return &settings[i]
		}
	}
	return nil
}

// values holds the settings that differ from their defaults.
type values map[string]string

func (v values) get(key string) string {
	if s, ok := v[key]; ok {
		return s
	}
	return findSetting(key).def
}

// changed lists the options that are not at their default, for the log.
func (v values) changed() string {
	var out []string
	for _, s := range settings {
		if val, ok := v[s.key]; ok && val != s.def && val != "" {
			if s.key == "password" || s.key == "username" || s.key == "proxy" || s.key == "extra" {
				val = "(set)" // can hold logins
			}
			out = append(out, s.key+"="+val)
		}
	}
	return strings.Join(out, " ")
}

func (v values) on(key string) bool { return v.get(key) == "on" }

func (v values) num(key string) int {
	n, _ := strconv.Atoi(v.get(key))
	return n
}

func (v values) clone() values {
	c := values{}
	for k, s := range v {
		c[k] = s
	}
	return c
}

// set checks and stores a value. An empty value restores the default.
func (v values) set(key, val string) error {
	s := findSetting(key)
	if s == nil {
		return fmt.Errorf("there is no option called %q", key)
	}
	val = strings.TrimSpace(val)
	if s.choices != "" {
		val = strings.ToLower(val)
		if s.choices == "off on" || s.choices == "on off" {
			switch val {
			case "yes", "y", "true", "1":
				val = "on"
			case "no", "n", "false", "0":
				val = "off"
			}
		}
		if val != "" && !contains(strings.Fields(s.choices), val) {
			return fmt.Errorf("%s can be: %s", key, strings.ReplaceAll(s.choices, " ", ", "))
		}
	}
	if val != "" && s.check != nil && !s.check.MatchString(val) {
		return fmt.Errorf("%q does not work for %s (%s)", val, key, s.help)
	}
	if key == "browser" && val != "" {
		val = strings.ToLower(val[:len(val)-len(afterColon(val))]) + afterColon(val)
		if val != "auto" && val != "none" && !supportedBrowser(val) {
			return fmt.Errorf("unknown browser %q", val)
		}
	}
	if key == "folder" && val != "" && val != s.def && !strings.HasPrefix(val, "~") {
		// stays the same place when run from another folder
		if abs, err := filepath.Abs(val); err == nil {
			val = abs
		}
	}
	if (key == "threads" || key == "media-threads") && val == "0" {
		val = "1"
	}
	if val == "" || val == s.def {
		delete(v, key)
	} else {
		v[key] = val
	}
	return nil
}

func afterColon(s string) string {
	if i := strings.IndexByte(s, ':'); i >= 0 {
		return s[i:]
	}
	return ""
}

// engineArgs translates the settings to gallery-dl options.
func (v values) engineArgs() []string {
	var args []string
	for _, s := range settings {
		if val := v[s.key]; val != "" && s.flag != "" && !(s.key == "names" && (val == "original" || val == "site")) {
			switch s.check {
			case reSize, reRate: // gallery-dl ignores values like 50MB
				parts := strings.Split(val, "-")
				for i := range parts {
					parts[i] = strconv.FormatInt(parseSize(parts[i]), 10)
				}
				val = strings.Join(parts, "-")
			case reDate:
				val = fullDate(val)
			}
			args = append(args, s.flag+"="+val)
		}
	}
	var filters []string
	if t := v["types"]; t != "" {
		var exts []string
		for _, e := range strings.FieldsFunc(strings.ToLower(t), func(r rune) bool { return r == ',' || r == ' ' }) {
			e = strings.TrimPrefix(unsafeName.ReplaceAllString(e, ""), ".")
			if e == "" {
				continue
			}
			exts = append(exts, "'"+e+"'")
			if e == "jpg" || e == "jpeg" {
				exts = append(exts, "'jpg'", "'jpeg'", "'jpe'")
			}
		}
		if len(exts) > 0 {
			filters = append(filters, "extension in ("+strings.Join(exts, ", ")+",)")
		}
	}
	if f := v["filter"]; f != "" {
		filters = append(filters, "("+f+")")
	}
	if len(filters) > 0 {
		args = append(args, "--filter="+strings.Join(filters, " and "))
	}
	for key, arg := range map[string]string{
		"info": "--write-info-json", "tag-files": "--write-tags",
	} {
		if v.on(key) {
			args = append(args, arg)
		}
	}
	if u := v.get("ugoira"); u != "off" && u != "mkv" { // mkv: see lossless()
		args = append(args, "--ugoira="+u)
	}
	if p := v.get("pack"); p != "off" {
		args = append(args, "--"+p)
	}
	if ip := v.get("ip"); ip != "auto" {
		args = append(args, "--force-ipv"+ip)
	}
	if v.get("check-cert") == "off" {
		args = append(args, "--no-check-certificate")
	}
	if v.get("config") == "off" {
		args = append(args, "--config-ignore")
	}
	if v.get("output") == "debug" {
		args = append(args, "--verbose")
	}
	return append(args, splitArgs(v["extra"])...)
}

// fullDate completes a date given as a year or month, which gallery-dl would
// take for a Unix timestamp.
func fullDate(s string) string {
	end := strings.IndexAny(s, "T ")
	if end < 0 {
		end = len(s)
	}
	switch end {
	case 4:
		return s[:4] + "-01-01" + s[4:]
	case 7:
		return s[:7] + "-01" + s[7:]
	}
	return s
}

// splitArgs splits a line like a shell would, as far as quotes go. Quotes
// inside a word are kept, since addresses may contain them.
func splitArgs(line string) []string {
	var out []string
	for {
		line = strings.TrimLeft(line, " \t\r\n")
		if line == "" {
			return out
		}
		var word strings.Builder
		for line != "" && !strings.ContainsRune(" \t\r\n", rune(line[0])) {
			q := line[0]
			opening := word.Len() == 0 || strings.HasSuffix(word.String(), "=")
			if (q == '"' || q == '\'') && opening {
				if end := strings.IndexByte(line[1:], q); end >= 0 {
					word.WriteString(line[1 : 1+end])
					line = line[end+2:]
					continue
				}
			}
			word.WriteByte(q)
			line = line[1:]
		}
		out = append(out, word.String())
	}
}

// parseSize reads values like 500k or 1.5M.
func parseSize(s string) int64 {
	s = strings.TrimRight(strings.ToLower(strings.TrimSpace(s)), "ib ")
	mult := 1.0
	if s != "" {
		if i := strings.IndexByte("kmgt", s[len(s)-1]); i >= 0 {
			mult = float64(int64(1) << (10 * (i + 1)))
			s = strings.TrimSpace(s[:len(s)-1])
		}
	}
	f, _ := strconv.ParseFloat(s, 64)
	return int64(f * mult)
}

func formatBytes(n int64) string {
	f := float64(n)
	for _, unit := range []string{"B", "KB", "MB", "GB"} {
		if f < 1000 {
			if f < 10 && unit != "B" {
				return fmt.Sprintf("%.1f %s", f, unit)
			}
			return fmt.Sprintf("%.0f %s", f, unit)
		}
		f /= 1024
	}
	return fmt.Sprintf("%.1f TB", f)
}
