package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// feedSite is a made-up site with a feed of pages that have a picture each.
// Its module asks for the pages one by one, like real ones do.
func feedSite(t *testing.T, a *app, pages int, serve func(w http.ResponseWriter, r *http.Request) bool) (link string, log func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := r.Cookie("session")
		line := r.URL.Path
		if c != nil {
			line += " " + c.Value
		}
		mu.Lock()
		seen = append(seen, line)
		mu.Unlock()
		if !serve(w, r) {
			return
		}
		if strings.HasSuffix(r.URL.Path, ".jpg") {
			w.Header().Set("Content-Type", "image/jpeg")
			io.WriteString(w, "\xff\xd8\xffpicture"+r.URL.Path)
			return
		}
		io.WriteString(w, `{"ok": true}`)
	}))
	t.Cleanup(srv.Close)
	mods := t.TempDir()
	os.WriteFile(filepath.Join(mods, "fixture.py"), []byte(`
from gallery_dl.extractor.common import Extractor, Message
class FixtureExtractor(Extractor):
    category = "fixture"
    subcategory = "feed"
    directory_fmt = ()
    filename_fmt = "{id}.{extension}"
    archive_fmt = "{id}"
    pattern = r"(https?://127\.0\.0\.1:\d+)/feed"
    example = "http://127.0.0.1:1/feed"
    def items(self):
        root = self.groups[0]
        headers = {"X-Token": self.cookies.get("session", domain="127.0.0.1") or ""}
        for num in range(1, self.config("pages") + 1):
            self.request(f"{root}/page/{num}", headers=headers)
            data = {"id": num, "content": "post", "extension": "jpg", "author": {"name": "someone"}}
            yield Message.Directory, "", data
            yield Message.Url, f"{root}/{num}.jpg", data
`), 0o644)
	writeFile(filepath.Join(a.home, ".config", "gallery-dl", "config.json"),
		[]byte(fmt.Sprintf(`{"extractor": {"module-sources": [%q, null], "pages": %d}}`, mods, pages)), 0o644)
	return srv.URL + "/feed", func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := seen
		seen = nil
		return out
	}
}

func count(lines []string, prefix string) (n int) {
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return
}

func savedMedia(t *testing.T, a *app) int {
	t.Helper()
	saves := findSaves(filepath.Join(a.home, "Archive"))
	if len(saves) == 0 {
		return 0
	}
	entries, _ := os.ReadDir(filepath.Join(saves[0], mediaDir))
	return len(entries)
}

func quickCookies(t *testing.T, check time.Duration) {
	oldCheck, oldReread := cookieCheck, cookieReread
	cookieCheck, cookieReread = check, 0
	t.Cleanup(func() { cookieCheck, cookieReread = oldCheck, oldReread })
}

var feedValues = values{"browser": "firefox", "mode": "media", "lossless": "off"}

// The login is replaced in the browser in the middle of a save. It must go
// on with the new one where it was, for pages and for pictures.
func TestCookiesAreRenewedWhileSaving(t *testing.T) {
	quickCookies(t, time.Hour)
	a := testApp(t)
	setCookies := fakeBrowser(t, a)
	var mu sync.Mutex
	valid := "long-first-login"
	link, log := feedSite(t, a, 6, func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/page/3" && valid == "long-first-login" {
			valid = "long-second-login"
			setCookies("127.0.0.1|session|"+valid, "other.test|session|private")
		}
		c, _ := r.Cookie("session")
		token := r.Header.Get("X-Token")
		if c == nil || c.Value != valid || strings.HasPrefix(r.URL.Path, "/page") && token != valid {
			w.WriteHeader(http.StatusForbidden)
			return false
		}
		return true
	})
	setCookies("127.0.0.1|session|" + valid)
	if code := a.save(context.Background(), link, feedValues, nil); code != exitOK {
		t.Errorf("exit %d", code)
	}
	lines := log()
	if count(lines, "/page/1 ") != 1 || count(lines, "/page/3 ") != 2 || count(lines, "/page/4 ") != 1 {
		t.Errorf("did not go on where it was: %q", lines)
	}
	if n := savedMedia(t, a); n != 6 {
		t.Errorf("%d files", n)
	}
	if got := a.vault.loadCookies("127.0.0.1"); len(got) != 1 || got[0].Value != "long-second-login" {
		t.Errorf("stored: %v", got)
	}
}

// Nothing newer in the browser: it must not ask again and again.
func TestRefusedWithoutNewerCookies(t *testing.T) {
	a := testApp(t)
	setCookies := fakeBrowser(t, a)
	link, log := feedSite(t, a, 3, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/page/2" {
			w.WriteHeader(http.StatusForbidden)
			return false
		}
		return true
	})
	setCookies("127.0.0.1|session|only")
	if code := a.save(context.Background(), link, feedValues, nil); code != exitPartial {
		t.Errorf("exit %d", code)
	}
	if lines := log(); count(lines, "/page/2") != 1 {
		t.Errorf("%q", lines)
	}
}

// Newer cookies are also used before the site refuses the old ones.
func TestCookiesAreWatched(t *testing.T) {
	quickCookies(t, 100*time.Millisecond)
	a := testApp(t)
	setCookies := fakeBrowser(t, a)
	link, log := feedSite(t, a, 8, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/page/2" {
			setCookies("127.0.0.1|session|second")
		}
		if strings.HasPrefix(r.URL.Path, "/page") {
			time.Sleep(300 * time.Millisecond)
		}
		return true
	})
	setCookies("127.0.0.1|session|first")
	if code := a.save(context.Background(), link, feedValues, nil); code != exitOK {
		t.Errorf("exit %d", code)
	}
	if lines := log(); count(lines, "/page/1 first") != 1 || count(lines, "/page/8 second") != 1 {
		t.Errorf("%q", lines)
	}
}

// A site replaces the login itself. The browser does not know, so the next
// save has to remember, until the browser has something newer.
func TestSiteRotatesCookies(t *testing.T) {
	for _, mode := range []string{"media", "page"} {
		t.Run(mode, func(t *testing.T) {
			a := testApp(t)
			setCookies := fakeBrowser(t, a)
			valid := "first"
			link, log := feedSite(t, a, 2, func(w http.ResponseWriter, r *http.Request) bool {
				c, _ := r.Cookie("session")
				if c == nil || c.Value != valid {
					w.WriteHeader(http.StatusUnauthorized)
					return false
				}
				if (r.URL.Path == "/page/1" || r.URL.Path == "/feed") && valid == "first" {
					valid = "second"
					http.SetCookie(w, &http.Cookie{Name: "session", Value: valid, Path: "/"})
				}
				return true
			})
			v := feedValues.clone()
			v["mode"] = mode
			setCookies("127.0.0.1|session|first")
			for i := 0; i < 3; i++ {
				if code := a.save(context.Background(), link, v, nil); code != exitOK {
					t.Errorf("save %d: exit %d, %q", i, code, log())
				}
				if lines := log(); i > 0 && strings.Contains(strings.Join(lines, "\n"), " first") {
					t.Errorf("save %d used the old login: %q", i, lines)
				}
			}
			fi, err := os.Stat(a.vault.rotatedFile("127.0.0.1"))
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Error(fi, err)
			}
			valid = "third"
			setCookies("127.0.0.1|session|third")
			a.cookies = nil
			if code := a.save(context.Background(), link, v, nil); code != exitOK {
				t.Errorf("exit %d", code)
			}
			if lines := log(); strings.Contains(strings.Join(lines, "\n"), " second") {
				t.Errorf("the browser's newer login was not used: %q", lines)
			}
		})
	}
}

// Removing the login cookie looks like success, but is not.
func TestSilentLogout(t *testing.T) {
	siteRules = append(siteRules, siteRule{hosts: "127.0.0.1", login: "session"})
	defer func() { siteRules = siteRules[:len(siteRules)-1] }()
	a := testApp(t)
	setCookies := fakeBrowser(t, a)
	link, _ := feedSite(t, a, 4, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/page/2" {
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "deleted", Path: "/", MaxAge: -1})
		}
		return true
	})
	setCookies("127.0.0.1|session|first")
	if code := a.save(context.Background(), link, feedValues, nil); code != exitPartial {
		t.Errorf("exit %d", code)
	}
	if fileSize(a.vault.rotatedFile("127.0.0.1")) >= 0 {
		t.Error("remembered a removed login")
	}
}

// A site limits requests: pages with a 429, pictures with a 429 for all
// threads at once, and one that says so in a 401.
func TestRateLimits(t *testing.T) {
	a := testApp(t)
	fakeBrowser(t, a)
	var mu sync.Mutex
	tries := map[string]int{}
	var closed time.Time
	early := 0
	link, _ := feedSite(t, a, 8, func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		tries[r.URL.Path]++
		if time.Now().Before(closed) {
			early++
		}
		first := tries[r.URL.Path] == 1
		switch {
		case r.URL.Path == "/page/2" && first, r.URL.Path == "/3.jpg" && tries[r.URL.Path] < 3:
			closed = time.Now().Add(time.Second)
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return false
		case r.URL.Path == "/page/5" && first:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"message": "Please wait a few minutes before you try again."}`)
			return false
		}
		return true
	})
	v := feedValues.clone()
	v["browser"], v["retries"] = "none", "1"
	if code := a.save(context.Background(), link, v, nil); code != exitOK {
		t.Errorf("exit %d", code)
	}
	if n := savedMedia(t, a); n != 8 {
		t.Errorf("%d files", n)
	}
	if early > 3 { // what was on its way already
		t.Errorf("%d requests during a pause", early)
	}
}

// With no patience left, what there is gets saved.
func TestRateLimitWithoutPatience(t *testing.T) {
	a := testApp(t)
	fakeBrowser(t, a)
	link, _ := feedSite(t, a, 3, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/2.jpg" {
			w.Header().Set("Retry-After", "7200")
			w.WriteHeader(http.StatusTooManyRequests)
			return false
		}
		return true
	})
	v := feedValues.clone()
	v["browser"], v["retries"], v["patience"] = "none", "0", "1"
	start := time.Now()
	if code := a.save(context.Background(), link, v, nil); code != exitPartial {
		t.Errorf("exit %d", code)
	}
	if n := savedMedia(t, a); n != 2 || time.Since(start) > 30*time.Second {
		t.Errorf("%d files after %s", n, time.Since(start))
	}
}

// The connection is gone for a while, for longer than the tries last.
func TestConnectionComesBack(t *testing.T) {
	a := testApp(t)
	fakeBrowser(t, a)
	var mu sync.Mutex
	var gone time.Time
	link, _ := feedSite(t, a, 3, func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/page/2" && gone.IsZero() {
			gone = time.Now().Add(3 * time.Second)
		}
		if time.Now().Before(gone) {
			c, _, _ := w.(http.Hijacker).Hijack()
			c.Close()
			return false
		}
		return true
	})
	v := feedValues.clone()
	v["browser"], v["retries"] = "none", "0"
	if code := a.save(context.Background(), link, v, nil); code != exitOK {
		t.Errorf("exit %d", code)
	}
	if n := savedMedia(t, a); n != 3 {
		t.Errorf("%d files", n)
	}
}

// The same limits for the page saver.
func TestPageRateLimit(t *testing.T) {
	a := testApp(t)
	var mu sync.Mutex
	tries := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tries[r.URL.Path]++
		n := tries[r.URL.Path]
		mu.Unlock()
		switch {
		case r.URL.Path == "/never.png":
			w.Header().Set("Retry-After", "9999")
			w.WriteHeader(http.StatusTooManyRequests)
		case n == 1:
			w.Header().Set("Retry-After", time.Now().Add(2*time.Second).UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusTooManyRequests)
		case r.URL.Path == "/a.png":
			w.Header().Set("Content-Type", "image/png")
			io.WriteString(w, "png")
		default:
			io.WriteString(w, "<title>T</title><img src=/a.png><img src=/never.png>")
		}
	}))
	defer srv.Close()
	start := time.Now()
	if code := a.save(context.Background(), srv.URL, values{"browser": "none", "mode": "page", "retries": "1"}, nil); code != exitOK {
		t.Errorf("exit %d", code)
	}
	if tries["/"] != 2 || tries["/a.png"] != 2 || tries["/never.png"] != 1 || time.Since(start) > 20*time.Second {
		t.Errorf("%v after %s", tries, time.Since(start))
	}
}
