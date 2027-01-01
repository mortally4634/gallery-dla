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
	threads int    // media files at the same time, where the CDN allows it
	page    func(u *url.URL) *url.URL
}

var siteRules = []siteRule{
	{hosts: "x.com twitter.com", shell: true, threads: 12},
	{hosts: "instagram.com", shell: true, threads: 6},
	{hosts: "bsky.app", shell: true, threads: 12},
	{hosts: "tiktok.com", shell: true, threads: 4},
	{hosts: "facebook.com", shell: true, threads: 4},
	{hosts: "threads.com threads.net", shell: true},
	{hosts: "pinterest.com pin.it", shell: true, threads: 12},
	{hosts: "reddit.com redd.it", shell: true, threads: 8, page: oldReddit},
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
	host = strings.ToLower(host)
	for _, r := range siteRules {
		for _, h := range strings.Fields(r.hosts) {
			if host == h || strings.HasSuffix(host, "."+h) {
				return r
			}
		}
	}
	return siteRule{}
}

// oldReddit is Reddit's version that works without scripts and includes the
// comments.
func oldReddit(u *url.URL) *url.URL {
	if !strings.HasSuffix(u.Hostname(), "reddit.com") || u.Hostname() == "old.reddit.com" {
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
