package main

import (
	"net/url"
	"regexp"
	"strings"
)

// siteRule adapts saving to one site.
type siteRule struct {
	hosts   string // space separated, subdomains included
	shell   bool   // the page is empty without scripts, so show its posts
	video   bool   // handled by yt-dlp
	feed    string // settings to ask about when a feed is entered
	single  string // part of the path that marks a single post
	login   string // cookie that visitors only have while logged in
	threads int    // media files at the same time, where the CDN allows it
	page    func(u *url.URL) *url.URL
}

var siteRules = []siteRule{
	{hosts: "x.com twitter.com", shell: true, threads: 12, single: "/status/", login: "auth_token",
		feed: "text-posts reposts own-replies quoted stop-after wait-requests"},
	{hosts: "instagram.com", shell: true, login: "sessionid", threads: 6},
	{hosts: "bsky.app", shell: true, threads: 12, single: "/post/",
		feed: "text-posts reposts own-replies quoted stop-after"},
	{hosts: "tiktok.com", shell: true, login: "sessionid", threads: 4},
	{hosts: "facebook.com", shell: true, login: "c_user", threads: 4},
	{hosts: "threads.com threads.net", shell: true, login: "sessionid"},
	{hosts: "patreon.com", shell: true, login: "session_id", threads: 4},
	{hosts: "pinterest.com pin.it", shell: true, threads: 12},
	{hosts: "reddit.com redd.it", shell: true, login: "reddit_session", threads: 8, page: oldReddit},
	{hosts: "tumblr.com", threads: 12},
	{hosts: "vk.com weibo.com weibo.cn snapchat.com plurk.com", shell: true, threads: 6},
	{hosts: "t.me telegram.me", page: telegramPreview},
	{hosts: "deviantart.com artstation.com flickr.com pixiv.net", threads: 6},
	{hosts: `youtube.com youtu.be twitch.tv vimeo.com dailymotion.com dai.ly
		soundcloud.com bandcamp.com rumble.com odysee.com streamable.com kick.com
		nicovideo.jp mixcloud.com bitchute.com loom.com bilibili.com ted.com
		linkedin.com 9gag.com`, shell: true, video: true, threads: 2},
}

func findRule(host string) siteRule {
	for _, r := range siteRules {
		for _, h := range strings.Fields(r.hosts) {
			if hostIs(host, h) {
				return r
			}
		}
	}
	return siteRule{}
}

func hostIs(host, domain string) bool {
	host = strings.ToLower(host)
	return host == domain || strings.HasSuffix(host, "."+domain)
}

var handle = regexp.MustCompile(`^@([A-Za-z0-9_.-]+)(?:@([A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+))?$`)

// handleLink turns a user name into the address of its profile: @name on X,
// @name.bsky.social on Bluesky, @name@server on Mastodon and the like. It
// returns an empty string for anything else.
func handleLink(s string) string {
	m := handle.FindStringSubmatch(s)
	switch {
	case m == nil:
		return ""
	case m[2] != "":
		return "https://" + m[2] + "/@" + m[1]
	case strings.Contains(m[1], "."):
		return "https://bsky.app/profile/" + m[1]
	case strings.Contains(m[1], "-"):
		return ""
	}
	return "https://x.com/" + m[1]
}

// oldReddit is Reddit's version that works without scripts and includes the
// comments.
func oldReddit(u *url.URL) *url.URL {
	if !hostIs(u.Hostname(), "reddit.com") || u.Hostname() == "old.reddit.com" {
		return nil
	}
	v := *u
	v.Host = "old.reddit.com"
	return &v
}

var telegramPath = regexp.MustCompile(`^/([A-Za-z][A-Za-z0-9_]{3,})(/\d+)?/?$`)

// telegramPreview shows a public channel's messages instead of a button that
// opens the app.
func telegramPreview(u *url.URL) *url.URL {
	m := telegramPath.FindStringSubmatch(u.Path)
	if m == nil || u.RawQuery != "" {
		return nil
	}
	v := *u
	v.Host = "t.me"
	if m[2] != "" {
		v.Path, v.RawQuery = "/"+m[1]+m[2], "embed=1&mode=tme"
	} else {
		v.Path = "/s/" + m[1]
	}
	return &v
}
