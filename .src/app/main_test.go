package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRewriteCSS(t *testing.T) {
	ref := func(a string, css bool) string { return fmt.Sprintf("<%s %v>", a, css) }
	for in, want := range map[string]string{
		`a{background:url(x.png)}`:               `a{background:url("<x.png false>")}`,
		`a{background:URL( "x y.png" )}`:         `a{background:url("<x y.png false>")}`,
		`@import "a.css"; b{content:"c.css"}`:    `@import "<a.css true>"; b{content:"c.css"}`,
		`@import url(a.css) screen;`:             `@import url("<a.css true>") screen;`,
		`/* url(no.png) */ a{}`:                  `/* url(no.png) */ a{}`,
		`a{src:url(a\)b.woff)}`:                  `a{src:url("<a)b.woff false>")}`,
		`a{fill:url(#grad)}`:                     `a{fill:url(#grad)}`,
		`@namespace svg url(http://w3.org/svg);`: `@namespace svg url(http://w3.org/svg);`,
		`a{background:url(unclosed`:              `a{background:url(unclosed`,
		`myurl(x)`:                               `myurl(x)`,
	} {
		if got := rewriteCSS(in, ref); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
	}
}

func rewriteForTest(t *testing.T, page string, opts htmlOptions) (string, *rewriter) {
	t.Helper()
	base, _ := url.Parse("https://site.test/dir/page")
	rf := newRefs()
	w := rewriteHTML(page, base, opts, rf, func(a string, css bool) *resource {
		if strings.Contains(a, "broken") {
			return &resource{url: a, err: errors.New("x")}
		}
		return &resource{url: a, name: strings.NewReplacer("https://", "", "/", "_", "?", "_", "&", "_").Replace(a)}
	})
	return string(rf.resolve(w.out.String())), w
}

func TestRewriteHTML(t *testing.T) {
	out, w := rewriteForTest(t, `<!doctype html><html><head><title>A &amp; B</title>
<base href="/other/"><meta http-equiv=refresh content="0;url=/x">
<link rel=stylesheet href=s.css integrity=abc><link rel=preconnect href=//cdn.test>
<script src=evil.js></script><script>document.write("<img src=no.png>")</script></head>
<body onload="steal()"><img src="a.png?x=1&amp;y=2" srcset="b.png 1x, c.png 2x">
<img src=spacer.gif data-src=real.jpg><noscript><img src=dup.jpg></noscript>
<img src=broken.png><a href="p2">n</a><a href="#top">t</a><a href="javascript:x()">j</a>
<div style="background:url('bg.png')"></div><iframe src="//video.test/1"></iframe></body></html>`, htmlOptions{})
	for _, want := range []string{
		`href="Files/site.test_other_s.css"`, `src="Files/site.test_other_a.png_x=1_y=2"`,
		`srcset="Files/site.test_other_b.png 1x, Files/site.test_other_c.png 2x"`,
		`src="Files/site.test_other_real.jpg"`, `src="data:,"`, `href="https://site.test/other/p2"`,
		`href="#top"`, `bg.png`, `src="about:blank"`, `script-src 'none'`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
	for _, bad := range []string{"<script", "steal", "javascript:", "refresh", "integrity", "preconnect", "<base", "no.png"} {
		if strings.Contains(out, bad) {
			t.Errorf("still contains %s", bad)
		}
	}
	if w.info.Title != "A & B" || len(w.embeds) != 1 {
		t.Errorf("info %+v embeds %v", w.info, w.embeds)
	}
	if t.Failed() {
		t.Log(out)
	}
}

func TestRewriteHTMLOddities(t *testing.T) {
	for _, page := range []string{"", "plain text", "<", "<img src=", "<p>unclosed <b", "<title>", "<script>", "\x00<a href='\x00'>"} {
		rewriteForTest(t, page, htmlOptions{})
	}
	out, _ := rewriteForTest(t, `<script src=a.js></script><a href=pic.JPG>x</a>`, htmlOptions{scripts: true, linked: true})
	if !strings.Contains(out, `src="Files/site.test_dir_a.js"`) || !strings.Contains(out, `href="Files/site.test_dir_pic.JPG"`) {
		t.Error(out)
	}
}

// A link that could not be saved goes back into the page as it was. It must
// not be able to add attributes of its own.
func TestFailedLinkIsEscaped(t *testing.T) {
	out, _ := rewriteForTest(t, `<a href='/broken.jpg?"onclick="x'>a</a>`, htmlOptions{linked: true})
	if strings.Contains(out, `"onclick`) || !strings.Contains(out, "https://site.test/broken.jpg") {
		t.Error(out)
	}
}

// Some sites refuse a browser name they can tell is not true.
func TestHonestRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.UserAgent(), "Firefox") {
			w.WriteHeader(419)
			return
		}
		fmt.Fprint(w, "<title>ok</title>")
	}))
	defer srv.Close()
	a := testApp(t)
	if code := a.save(context.Background(), srv.URL, values{"browser": "none", "mode": "page"}, nil); code != exitOK {
		t.Errorf("exit %d", code)
	}
}

func TestParseLink(t *testing.T) {
	for in, want := range map[string]string{
		"example.com/a":            "https://example.com/a",
		"HTTP://Example.com":       "http://Example.com",
		"abc.onion/x":              "http://abc.onion/x",
		"example.com:8080/a":       "https://example.com:8080/a",
		"localhost:80":             "http://localhost:80",
		"ytdl:https://a.test/v":    "ytdl:https://a.test/v",
		"https://a.test/?q=a b&":   "https://a.test/?q=a b&",
		"@NASA":                    "https://x.com/NASA",
		"@bsky.app":                "https://bsky.app/profile/bsky.app",
		"@Gargron@mastodon.social": "https://mastodon.social/@Gargron",
	} {
		u, err := parseLink(in)
		if err != nil || u.String() != want {
			t.Errorf("%s: got %v, %v", in, u, err)
		}
	}
	if _, err := parseLink("https://"); err == nil {
		t.Error("accepted an empty host")
	}
}

func TestParseArgs(t *testing.T) {
	inv, err := parseArgs([]string{"--mode", "page", "-R5", "https://a.test/?x=--y", "--range=1-3", "--scripts",
		"--write-tags", "--exec", "echo {}", "-o", "a.b=c", "--tor", "always", "--", "-odd"})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(inv.links) != "[https://a.test/?x=--y -odd]" {
		t.Error(inv.links)
	}
	if fmt.Sprint(inv.extra) != "[--write-tags --exec echo {} -o a.b=c]" {
		t.Errorf("%q", inv.extra)
	}
	for k, want := range map[string]string{"mode": "page", "retries": "5", "range": "1-3", "scripts": "on", "tor": "always"} {
		if inv.vals.get(k) != want {
			t.Errorf("%s = %q", k, inv.vals.get(k))
		}
	}
	for _, bad := range [][]string{{"--nope"}, {"--range"}, {"--mode", "x"}, {"--threads", "many"}, {"--browser", "netscape"}} {
		if _, err := parseArgs(bad); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}

// The printed command has to mean the same as what was typed.
func TestCommandLine(t *testing.T) {
	inv, _ := parseArgs([]string{"--names", "{id} it's.{extension}", "--threads", "32", "--username", "me",
		"--password", "secret", "--write-tags", "https://a.test/?a=1&b=$c"})
	got := commandLine("./gallery-dla", "linux", inv)
	want := `./gallery-dla --names '{id} it'\''s.{extension}' --threads 32 --write-tags 'https://a.test/?a=1&b=$c'`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	win := commandLine(`.\gallery-dla-windows.exe`, "windows", &invocation{vals: values{"mode": "page"}, links: []string{"https://a.test/?a=1&b=2"}})
	if win != `.\gallery-dla-windows.exe --mode page "https://a.test/?a=1&b=2"` {
		t.Error(win)
	}
}

func TestSplitArgs(t *testing.T) {
	got := splitArgs(`https://a.test/it's --filter "a and b" --names='x y' https://b.test/"q"`)
	want := []string{`https://a.test/it's`, "--filter", "a and b", "--names=x y", `https://b.test/"q"`}
	if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", want) {
		t.Errorf("%q", got)
	}
}

func TestStore(t *testing.T) {
	dir := t.TempDir()
	st := &store{filepath.Join(dir, ".store")}
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(s), 0o644)
		return p
	}
	a, b, c := write("a", "same"), write("b", "same"), write("c", "other")
	_, _, r1, _ := st.ingest(a)
	_, _, r2, _ := st.ingest(b)
	_, _, r3, _ := st.ingest(c)
	if r1 || !r2 || r3 {
		t.Error("reuse", r1, r2, r3)
	}
	fa, _ := os.Stat(a)
	fb, _ := os.Stat(b)
	if !os.SameFile(fa, fb) {
		t.Error("stored twice")
	}
	if n, _ := st.prune(); n != 0 {
		t.Error("pruned files in use")
	}
	os.Remove(a)
	os.Remove(b)
	if n, freed := st.prune(); n != 1 || freed != 4 {
		t.Error("prune", n, freed)
	}
}

func TestOnionNeedsTor(t *testing.T) {
	tr, _ := newTransport(netOptions{timeout: time.Second, threads: 2, proxy: "http://127.0.0.1:1"})
	_, err := (&http.Client{Transport: tr}).Get("http://abc.onion/")
	if !errors.Is(err, errOnion) {
		t.Errorf("got %v", err)
	}
	srv := httptest.NewServer(http.RedirectHandler("http://abc.onion/", 302))
	defer srv.Close()
	tr, _ = newTransport(netOptions{timeout: time.Second, threads: 2})
	if _, err = (&http.Client{Transport: tr}).Get(srv.URL); !errors.Is(err, errOnion) {
		t.Errorf("redirect: got %v", err)
	}
}

// Through Tor, names must be resolved by the proxy.
func TestTorResolvesRemotely(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	asked := make(chan string, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 512)
		c.Read(buf)
		c.Write([]byte{5, 2})
		c.Read(buf)
		c.Write([]byte{1, 0})
		n, _ := c.Read(buf)
		if n > 5 && buf[3] == 3 {
			asked <- string(buf[5 : 5+int(buf[4])])
		} else {
			asked <- "an IP address"
		}
	}()
	tr, _ := newTransport(netOptions{tor: l.Addr().String(), timeout: time.Second, threads: 2})
	go (&http.Client{Transport: tr, Timeout: 2 * time.Second}).Get("http://abc.onion/")
	select {
	case host := <-asked:
		if host != "abc.onion" {
			t.Errorf("asked the proxy for %s", host)
		}
	case <-time.After(3 * time.Second):
		t.Error("the proxy was not used")
	}
}

func TestCookies(t *testing.T) {
	all := []cookie{
		{Name: "a", Value: "1", Domain: ".example.co.uk", Path: "/"},
		{Name: "b", Value: "2", Domain: "www.example.co.uk", Path: "/", Secure: true, Expires: 4e9},
		{Name: "old", Value: "3", Domain: ".example.co.uk", Path: "/", Expires: 1},
		{Name: "c", Value: "4", Domain: ".other.co.uk", Path: "/"},
	}
	own := siteCookies(all, "www.example.co.uk")
	if len(own) != 2 {
		t.Fatalf("%+v", own)
	}
	v := vault{filepath.Join(t.TempDir(), ".credentials")}
	if err := v.saveCookies("www.example.co.uk", own); err != nil {
		t.Fatal(err)
	}
	if got := v.loadCookies("example.co.uk"); fmt.Sprint(got) != fmt.Sprint(own) {
		t.Errorf("%+v", got)
	}
	if err := v.saveLogin("www.example.co.uk", login{"me", "pw"}); err != nil {
		t.Fatal(err)
	}
	if l := v.login("m.example.co.uk"); l == nil || l.Password != "pw" {
		t.Error("login not found")
	}
	if runtime.GOOS != "windows" {
		for p, want := range map[string]fs.FileMode{v.dir: 0o700, v.loginFile(): 0o600, v.cookieFile("example.co.uk"): 0o600} {
			if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
				t.Errorf("%s: %v %v", p, fi.Mode(), err)
			}
		}
	}
}

func TestSiteRules(t *testing.T) {
	for in, want := range map[string]string{
		"https://t.me/telegram":             "https://t.me/s/telegram",
		"https://t.me/telegram/300":         "https://t.me/telegram/300?embed=1&mode=tme",
		"https://www.reddit.com/r/a/?x=1":   "https://old.reddit.com/r/a/?x=1",
		"https://t.me/s/telegram":           "",
		"https://old.reddit.com/r/a/":       "",
		"https://t.me/+AbCdEfInviteLink":    "",
		"https://notreddit.com.evil.test/a": "",
	} {
		u, _ := url.Parse(in)
		got := ""
		if r := findRule(u.Hostname()); r.page != nil {
			if v := r.page(u); v != nil {
				got = v.String()
			}
		}
		if got != want {
			t.Errorf("%s -> %s", in, got)
		}
	}
	if !findRule("m.youtube.com").video || findRule("notx.com").shell {
		t.Error("host matching")
	}
	if rangeEnd("1-5") != "5" || rangeEnd("7") != "7" || rangeEnd("3-") != "" || rangeEnd("1,5") != "" {
		t.Error("rangeEnd")
	}
}

func TestPlainText(t *testing.T) {
	if got := plainText(`<p>One<br>two &amp; <a href="x">three</a></p><script>bad()</script><p>four</p>`); got != "One\ntwo & three\nfour" {
		t.Errorf("%q", got)
	}
	if got := plainText("1 < 2 & 3"); got != "1 < 2 & 3" {
		t.Errorf("%q", got)
	}
	if got := linkify(`see https://a.test/x?a=1&b=2. <b>`); got != `see <a href="https://a.test/x?a=1&amp;b=2">https://a.test/x?a=1&amp;b=2</a>. &lt;b&gt;` {
		t.Error(got)
	}
}

func TestUnusedPython(t *testing.T) {
	for name, skip := range map[string]bool{
		"python/Lib/threading.py":                false,
		"python/lib/python3.13/threading.py":     false,
		"python/Lib/sqlite3/__init__.py":         false,
		"python/DLLs/_ssl.pyd":                   false,
		"python/lib/libpython3.13.so.1.0":        false,
		"python/lib/python3.13/lib-dynload/x.so": false,
		"python/LICENSE.txt":                     false,
		"python/lib/thread2.8.9/x.tcl":           true,
		"python/lib/tcl9.0/init.tcl":             true,
		"python/Lib/test/test_os.py":             true,
		"python/lib/python3.13/idlelib/a.py":     true,
		"python/include/python3.13/Python.h":     true,
	} {
		if unusedPython.MatchString(name) != skip {
			t.Errorf("%s: skip should be %v", name, skip)
		}
	}
}

func TestProjectDir(t *testing.T) {
	root := t.TempDir()
	release := filepath.Join(root, "releases", "v1.0.0")
	if projectDir(release) != release {
		t.Error("used the parent of an unrelated folder")
	}
	os.MkdirAll(filepath.Join(root, ".src"), 0o755)
	os.WriteFile(filepath.Join(root, ".src", "build.py"), nil, 0o644)
	if projectDir(release) != root || projectDir(root) != root {
		t.Error("project folder not found")
	}
}

func testApp(t *testing.T) *app {
	t.Helper()
	src, _ := filepath.Abs("..")
	t.Setenv("GALLERY_DLA_SRC", src)
	home := t.TempDir()
	t.Chdir(home) // where the program is, so saves go to Archive/
	a := &app{home: home, ui: &ui{quiet: true}, vault: vault{filepath.Join(home, ".credentials")}}
	t.Cleanup(a.close)
	return a
}

// A whole save, with a login cookie that must reach the page but neither
// other sites nor the archive.
func TestSave(t *testing.T) {
	const secret = "s3cr3t-session"
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			t.Error("cookie sent to another site")
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("png"))
	}))
	defer other.Close()
	otherURL := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)

	hits := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("session"); err != nil || c.Value != secret {
			t.Error("page requested without the cookie")
		}
		http.SetCookie(w, &http.Cookie{Name: "session", Value: secret})
		fmt.Fprintf(w, `<title>Hello</title><link rel=stylesheet href=/s.css><img src="%s/x.png"><img src=/a.png><img src=/gone.png>`, otherURL)
	})
	mux.HandleFunc("/s.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		fmt.Fprint(w, `@import "s.css"; body{background:url(a.png)}`)
	})
	mux.HandleFunc("/a.png", func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("ETag", `"1"`)
		if r.Header.Get("If-None-Match") == `"1"` {
			w.WriteHeader(304)
			return
		}
		w.Write([]byte("image"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	a := testApp(t)
	jar := filepath.Join(a.home, "cookies.txt")
	os.WriteFile(jar, []byte("127.0.0.1\tFALSE\t/\tFALSE\t0\tsession\t"+secret+"\n"), 0o600)
	v := values{"cookies": jar, "config": "off"}
	for i := 0; i < 2; i++ {
		if code := a.save(context.Background(), srv.URL+"/page", v, nil); code != exitOK {
			t.Fatalf("save %d: exit %d", i, code)
		}
	}
	saves := findSaves(filepath.Join(a.home, "Archive"))
	if len(saves) != 2 {
		t.Fatalf("%d saves", len(saves))
	}
	if hits != 2 {
		t.Errorf("image requested %d times", hits)
	}
	var d details
	readJSON(filepath.Join(saves[0], "details.json"), &d)
	if d.Title != "Hello" || !d.Complete || !d.Cookies || len(d.Failed) != 1 || len(d.Files) != 5 {
		b, _ := json.MarshalIndent(d, "", " ")
		t.Errorf("%s", b)
	}
	if a.verify(filepath.Join(a.home, "Archive")) != exitOK {
		t.Error("verify")
	}
	filepath.WalkDir(filepath.Join(a.home, "Archive"), func(p string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if b, _ := os.ReadFile(p); strings.Contains(string(b), secret) {
				t.Errorf("login data in %s", p)
			}
		}
		return nil
	})
	if b, err := os.ReadFile(a.vault.cookieFile("127.0.0.1")); err != nil || !strings.Contains(string(b), secret) {
		t.Error("cookie not kept in .credentials")
	}
	os.Chmod(filepath.Join(saves[0], "index.html"), 0o644)
	os.WriteFile(filepath.Join(saves[0], "index.html"), []byte("x"), 0o644)
	if a.verify(filepath.Join(a.home, "Archive")) == exitOK {
		t.Error("damage not noticed")
	}
}

func TestSaveFailures(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<title>Log in</title>") })
	mux.Handle("/private", http.RedirectHandler("/login?next=x", 302))
	mux.HandleFunc("/bot", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<title>Checking</title><script id="anubis_challenge">{}</script>`)
	})
	mux.HandleFunc("/doc.pdf", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		w.Write([]byte("%PDF"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	a := testApp(t)
	v := values{"browser": "none", "mode": "page", "config": "off"}
	for _, p := range []string{"/private", "/bot", "/404"} {
		if code := a.save(context.Background(), srv.URL+p, v, nil); code != exitFailed {
			t.Errorf("%s: exit %d", p, code)
		}
	}
	if left := findSaves(filepath.Join(a.home, "Archive")); len(left) != 0 {
		t.Errorf("failed saves left behind: %v", left)
	}
	if code := a.save(context.Background(), srv.URL+"/doc.pdf", v, nil); code != exitOK {
		t.Errorf("pdf: exit %d", code)
	}
	if code := a.save(context.Background(), "http://abc.onion/", values{"tor": "never", "mode": "page"}, nil); code != exitFailed {
		t.Errorf("onion without tor: exit %d", code)
	}
}

// Parallel downloads and reuse through gallery-dl.
func TestSaveMedia(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gallery" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte("\xff\xd8\xff" + r.URL.Path))
	}))
	defer srv.Close()
	a := testApp(t)
	mods := t.TempDir()
	os.WriteFile(filepath.Join(mods, "fixture.py"), []byte(`
from gallery_dl.extractor.common import Extractor, Message
class FixtureExtractor(Extractor):
    category = "fixture"
    subcategory = "gallery"
    directory_fmt = ("{category}",)
    filename_fmt = "{num:>02}.{extension}"
    archive_fmt = "{num}"
    pattern = r"(https?://127\.0\.0\.1:\d+)/gallery"
    example = "http://127.0.0.1:1/gallery"
    def items(self):
        for post in range(3):
            data = {"content": f"post <{post}>", "author": {"name": "someone"}, "extension": "jpg"}
            yield Message.Directory, "", data
            for n in range(10):
                data["num"] = post * 10 + n
                yield Message.Url, f"{self.groups[0]}/{data['num']}.jpg", data
`), 0o644)
	v := values{"browser": "none", "config": "off"}
	for i := 0; i < 2; i++ {
		if code := a.save(context.Background(), srv.URL+"/gallery", v, []string{"-X", mods}); code != exitOK {
			t.Fatalf("exit %d", code)
		}
	}
	saves := findSaves(filepath.Join(a.home, "Archive"))
	for n := 0; n < 30; n++ {
		name := fmt.Sprintf("%02d.jpg", n)
		p0, p1 := filepath.Join(saves[0], "Media", name), filepath.Join(saves[1], "Media", name)
		b, err := os.ReadFile(p0)
		if err != nil || string(b) != fmt.Sprintf("\xff\xd8\xff/%d.jpg", n) {
			t.Errorf("%s: %q %v", name, b, err)
			continue
		}
		f0, _ := os.Stat(p0)
		f1, _ := os.Stat(p1)
		if !os.SameFile(f0, f1) {
			t.Errorf("%s stored twice", name)
		}
	}
	page, _ := os.ReadFile(filepath.Join(saves[0], "index.html"))
	if strings.Count(string(page), "<article>") != 3 || strings.Count(string(page), "<img") != 30 || !strings.Contains(string(page), "post &lt;2&gt;") {
		t.Errorf("posts page: %s", page)
	}
}

// What is typed with a link wins over saved options, also when it is the
// default.
func TestTypedOptionsWin(t *testing.T) {
	inv, err := parseArgs([]string{"--mode", "full", "--threads", "8", "https://a.test/"})
	if err != nil {
		t.Fatal(err)
	}
	got := inv.over(values{"mode": "page", "threads": "4", "scripts": "on"})
	if got.get("mode") != "full" || got.get("threads") != "8" || !got.on("scripts") {
		t.Error(got)
	}
}

// gallery-dl silently ignores sizes like 50MB and takes 2026 for a timestamp.
func TestEngineArgs(t *testing.T) {
	v := values{}
	for key, val := range map[string]string{"max-size": "50MB", "min-size": "1.5 k", "speed": "800k-2M",
		"after": "2026", "before": "2026-03T10:00", "types": " , "} {
		if err := v.set(key, val); err != nil {
			t.Fatal(err)
		}
	}
	got := strings.Join(v.engineArgs(), " ")
	want := "--date-after=2026-01-01 --date-before=2026-03-01T10:00 --filesize-min=1536 --filesize-max=52428800 --limit-rate=819200-2097152"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	v = values{"types": "jpg,.PNG"}
	if got := strings.Join(v.engineArgs(), " "); got != "--filter=extension in ('jpg', 'jpg', 'jpeg', 'jpe', 'png',)" {
		t.Error(got)
	}
}

func TestFolderSetting(t *testing.T) {
	t.Chdir(t.TempDir())
	wd, _ := os.Getwd()
	for in, want := range map[string]string{"saves": filepath.Join(wd, "saves"), "~/x": "~/x", ".": "."} {
		v := values{}
		v.set("folder", in)
		if got := v.get("folder"); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
	a := testApp(t)
	os.MkdirAll(a.vault.dir, 0o700)
	os.WriteFile(a.settingsFile(), []byte(`{"folder": "old"}`), 0o600)
	if got := a.folder(a.loadSettings()); got != filepath.Join(a.home, "old") {
		t.Error(got)
	}
}

func TestSaveDirStaysInside(t *testing.T) {
	root := t.TempDir()
	for _, link := range []string{"https://../x", "https://.../..", "https://a.test/../../..", "https://.store/objects"} {
		u, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}
		dir, err := saveDir(root, u, time.Now(), false)
		rel, _ := filepath.Rel(root, dir)
		if err != nil || !filepath.IsLocal(rel) || strings.Count(rel, string(filepath.Separator)) != 2 || strings.HasPrefix(rel, ".store") {
			t.Errorf("%s: %s %v", link, rel, err)
		}
	}
}

func TestShortWindowsPath(t *testing.T) {
	for in, want := range map[string]string{
		`\\?\C:\a\b.jpg`:          `C:\a\b.jpg`,
		`\\?\UNC\srv\share\b.jpg`: `\\srv\share\b.jpg`,
		"/home/a/b.jpg":           "/home/a/b.jpg",
	} {
		if got := shortWindowsPath(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

// A site that stops in the middle of a file must not hang the save, and a
// file that was cut short is asked for again.
func TestStalledDownload(t *testing.T) {
	var tries sync.Map
	first := func(path string) bool { _, seen := tries.LoadOrStore(path, true); return !seen }
	hang := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		if first("/page") {
			w.Header().Set("Content-Length", "5000")
			fmt.Fprint(w, "<title>cut")
			return
		}
		fmt.Fprint(w, "<title>whole</title><img src=slow.png><img src=dead.png>")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Content-Length", "6")
		fmt.Fprint(w, "abc")
		if r.URL.Path == "/dead.png" || first(r.URL.Path) {
			w.(http.Flusher).Flush()
			select {
			case <-hang:
			case <-r.Context().Done():
			}
			return
		}
		fmt.Fprint(w, "def")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer close(hang)
	a := testApp(t)
	start := time.Now()
	v := values{"browser": "none", "mode": "page", "timeout": "1", "retries": "1"}
	if code := a.save(context.Background(), srv.URL+"/page", v, nil); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	if time.Since(start) > 10*time.Second {
		t.Error("took", time.Since(start))
	}
	save := findSaves(filepath.Join(a.home, "Archive"))[0]
	var d details
	readJSON(filepath.Join(save, "details.json"), &d)
	if d.Title != "whole" || len(d.Failed) != 1 || !strings.Contains(d.Failed[0].Error, "stopped sending") {
		t.Errorf("%+v", d)
	}
	for _, f := range d.Files {
		if strings.HasPrefix(f.Path, "Files/slow") && f.Size != 6 {
			t.Errorf("%+v", f)
		}
	}
}

// Ctrl-C has to reach gallery-dl when it runs by itself.
func TestPlainKeepsInterrupt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip()
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	a := testApp(t)
	a.eng.command = []string{"python3", "-c", "import signal, sys; open(sys.argv[-1], 'w').write(str(signal.getsignal(signal.SIGINT)))"}
	a.eng.env = os.Environ()
	if code := a.plain([]string{out}); code != exitOK {
		t.Fatal(code)
	}
	if b, _ := os.ReadFile(out); !strings.Contains(string(b), "default_int_handler") {
		t.Errorf("gallery-dl would ignore Ctrl-C: %s", b)
	}
}

func TestFeedAnswers(t *testing.T) {
	v := values{}
	for _, c := range [][3]string{{"text-posts", "n", "off"}, {"reposts", "Y", "on"}, {"own-replies", "y", "all"},
		{"own-replies", "N", "none"}, {"own-replies", "s", "self"}, {"stop-after", "5", "5"}, {"wait-requests", "2", "2"}} {
		if err := v.set(c[0], feedAnswer(c[0], c[1])); err != nil || v.get(c[0]) != c[2] {
			t.Errorf("%v: %s %v", c, v.get(c[0]), err)
		}
	}
	for key, want := range map[string]string{"text-posts": "[y/N]", "reposts": "[Y/n]", "own-replies": "[s]", "stop-after": "[5]", "wait-requests": "[2]"} {
		if got := answerHint(key, v); got != want {
			t.Errorf("%s: %s", key, got)
		}
	}
	if answerHint("wait-requests", values{}) != "[1.5]" {
		t.Error("delay hint")
	}
	for _, q := range feedQuestions {
		if findSetting(q.key) == nil {
			t.Error(q.key)
		}
	}
}

// A feed of 6 posts, the third without media. After a first save, stop-after
// ends the second one early, and -A does the same by files.
func TestFeedOptions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/feed" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte("\xff\xd8\xff" + r.URL.Path))
	}))
	defer srv.Close()
	a := testApp(t)
	mods := t.TempDir()
	os.WriteFile(filepath.Join(mods, "fixture.py"), []byte(`
import os
from gallery_dl.extractor.common import Extractor, Message
class FixtureExtractor(Extractor):
    category = "fixture"
    subcategory = "feed"
    directory_fmt = ()
    filename_fmt = "{num}.{extension}"
    archive_fmt = "{num}"
    pattern = r"(https?://127\.0\.0\.1:\d+)/feed"
    example = "http://127.0.0.1:1/feed"
    def items(self):
        newest = int(self.config("newest"))
        for num in range(newest, newest - 6, -1):
            data = {"content": f"post {num}", "num": num, "extension": "jpg"}
            yield Message.Directory, "", data
            if num != 4:
                yield Message.Url, f"{self.groups[0]}/{num}.jpg", data
`), 0o644)
	run := func(v values, newest string, extra ...string) (posts, files int) {
		t.Helper()
		v["browser"], v["config"] = "none", "off"
		if code := a.save(context.Background(), srv.URL+"/feed", v, append([]string{"-X", mods, "-o", "newest=" + newest}, extra...)); code != exitOK {
			t.Fatalf("exit %d", code)
		}
		save := findSaves(filepath.Join(a.home, "Archive"))[0]
		all, _ := os.ReadDir(filepath.Join(save, "Posts"))
		got, _ := os.ReadDir(filepath.Join(save, "Media"))
		return len(all), len(got)
	}
	if p, f := run(values{}, "6"); p != 6 || f != 5 {
		t.Errorf("first: %d posts, %d files", p, f)
	}
	// 8 and 7 are new, 6 and 5 known, 4 has no media
	if p, f := run(values{"stop-after": "2"}, "8"); p != 4 || f != 4 {
		t.Errorf("stop-after: %d posts, %d files", p, f)
	}
	if p, f := run(values{"stop-after": "2", "refetch": "on"}, "8"); p != 6 || f != 5 {
		t.Errorf("refetch: %d posts, %d files", p, f)
	}
	if _, f := run(values{}, "9", "-A", "3"); f != 4 {
		t.Errorf("-A: %d files", f)
	}
	if p, _ := run(values{"text-posts": "off"}, "6"); p != 5 {
		t.Errorf("text-posts off: %d posts", p)
	}
}

func TestFeedOwner(t *testing.T) {
	nasa := &post{Author: "NASA", Handle: "NASA"}
	bsky := &post{Author: "Bluesky", Handle: "bsky.app"}
	for _, c := range []struct {
		posts []*post
		want  string
	}{{[]*post{nasa}, ""}, {[]*post{nasa, nasa}, "NASA"}, {[]*post{bsky, bsky}, "Bluesky (@bsky.app)"},
		{[]*post{nasa, bsky}, ""}, {[]*post{{}, {}}, ""}, {[]*post{nasa, bsky, bsky}, "Bluesky (@bsky.app)"}} {
		got := ""
		if p := feedOwner(c.posts); p != nil {
			got = p.name()
		}
		if got != c.want {
			t.Errorf("%q, want %q", got, c.want)
		}
	}
	if mentions("X", nasa) || !mentions("nasa (@NASA) / X", nasa) {
		t.Error("mentions")
	}
}

// If this program is killed, its downloads must not go on without it.
func TestEngineStopsWithParent(t *testing.T) {
	asked, hang := make(chan struct{}, 9), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(hang)
	a := testApp(t)
	s, err := a.eng.standby()
	if err != nil {
		t.Fatal(err)
	}
	job, _ := json.Marshal(&mediaJob{URL: srv.URL + "/a.jpg", Dir: filepath.Join(a.home, "media"), Args: []string{"--config-ignore"}})
	s.in.Write(append(job, '\n'))
	select {
	case <-asked:
	case <-time.After(20 * time.Second):
		t.Fatal("no download: ", s.stderr.last())
	}
	s.in.Close() // what the system does when a process dies
	done := make(chan struct{})
	go func() { s.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		s.cmd.Process.Kill()
		t.Error("still running")
	}
}

// Going back from a question with Ctrl-D must not also end the program.
func TestCtrlDIsReadOnce(t *testing.T) {
	in := strings.NewReader("one\r\x04two\r")
	tm := newTerminal(in, io.Discard)
	if line, err := tm.ReadLine(); line != "one" || err != nil {
		t.Fatal(line, err)
	}
	if _, err := tm.ReadLine(); err != io.EOF {
		t.Fatal(err)
	}
	tm = renewTerminal(tm, strings.NewReader("two\r"), io.Discard)
	if line, err := tm.ReadLine(); line != "two" || err != nil {
		t.Errorf("%q %v", line, err)
	}
	if tm.History.Len() != 2 || tm.History.At(1) != "one" {
		t.Error("history lost")
	}
}

// Two saves of a feed in which one post was edited, one deleted and one
// added, with everything a save should contain.
func TestSaveLayoutAndChanges(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/feed":
			http.NotFound(w, r)
		case strings.HasSuffix(r.URL.Path, ".jpg"):
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte("\xff\xd8\xff" + r.URL.Path))
		default:
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte("\x89PNG avatar"))
		}
	}))
	defer srv.Close()
	a := testApp(t)
	mods := t.TempDir()
	state := filepath.Join(mods, "state.json")
	os.WriteFile(filepath.Join(mods, "fixture.py"), []byte(`
import json
from gallery_dl.extractor.common import Extractor, Message
class FixtureExtractor(Extractor):
    category = "fixture"
    subcategory = "feed"
    directory_fmt = ("sub",)
    filename_fmt = "{id}.{extension}"
    archive_fmt = "{id}"
    pattern = r"(https?://127\.0\.0\.1:\d+)/feed"
    example = "http://127.0.0.1:1/feed"
    def items(self):
        root = self.groups[0]
        for id, text, media in json.load(open(self.config("state"))):
            data = {"id": id, "content": text, "extension": "jpg", "_private": "no",
                    "author": {"name": "someone", "avatar": root + "/avatar"}, "reply_id": 1 if id == 2 else 0}
            yield Message.Directory, "", data
            if media:
                yield Message.Url, f"{root}/{id}.jpg", data
`), 0o644)
	// options typed by the user would turn off looking for deleted posts
	t.Setenv("XDG_CONFIG_HOME", a.home)
	config := filepath.Join(a.home, "gallery-dl", "config.json")
	writeFile(config, []byte(fmt.Sprintf(`{"extractor": {"module-sources": [%q, null], "state": %q}}`, mods, state)), 0o644)
	save := func(posts string, v values) string {
		t.Helper()
		os.WriteFile(state, []byte(posts), 0o644)
		v["browser"] = "none"
		if code := a.save(context.Background(), srv.URL+"/feed", v, nil); code != exitOK {
			t.Fatalf("exit %d", code)
		}
		return findSaves(filepath.Join(a.home, "Archive"))[0]
	}
	tree := func(dir string) string {
		var out []string
		filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
			if rel, _ := filepath.Rel(dir, p); !e.IsDir() && !strings.HasPrefix(rel, "Files") {
				out = append(out, filepath.ToSlash(rel))
			}
			return nil
		})
		return strings.Join(out, " ")
	}
	first := save(`[[1, "one", true], [2, "two", false], [3, "three", true]]`, values{"export": "all"})
	want := "Media/1.jpg Media/3.jpg Metadata/1.jpg.json Metadata/3.jpg.json " +
		"Posts/1.json Posts/2.json Posts/3.json details.json index.html posts.csv posts.txt"
	if got := tree(first); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	page, _ := os.ReadFile(filepath.Join(first, "index.html"))
	if !strings.Contains(string(page), `Reply to <a href="index.html#p1">`) || strings.Count(string(page), `class="avatar" src="Files/avatar-`) != 3 {
		t.Errorf("%s", page)
	}
	if b, _ := os.ReadFile(filepath.Join(first, "Metadata", "1.jpg.json")); !strings.Contains(string(b), `"content": "one"`) || strings.Contains(string(b), "_private") {
		t.Errorf("metadata: %s", b)
	}

	second := save(`[[4, "four", true], [1, "one!", true], [2, "two", false]]`, values{"per-page": "2"})
	want = "Media/1.jpg Media/4.jpg Metadata/1.jpg.json Metadata/4.jpg.json " +
		"Posts/1.json Posts/2.json Posts/4.json details.json index-2.html index.html"
	if got := tree(second); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	var d details
	readJSON(filepath.Join(second, "details.json"), &d)
	if d.Changes == nil || fmt.Sprint(d.Changes.New, d.Changes.Edited, d.Changes.Gone) != "[4] [1] [3]" {
		t.Errorf("%+v", d.Changes)
	}
	if a.verify(filepath.Join(a.home, "Archive")) != exitOK {
		t.Error("verify")
	}
	index, err := os.ReadFile(filepath.Join(a.home, "Archive", "index.html"))
	if err != nil || strings.Count(string(index), "<li>") != 2 || !strings.Contains(string(index), "1 new, 1 edited, 1 gone") {
		t.Errorf("index: %v %s", err, index)
	}
	if len(findSaves(filepath.Join(a.home, "Archive"))) != 2 {
		t.Error("the index counts as a save")
	}
}

// Posts only count as gone if both saves were meant to have all of them.
func TestGonePosts(t *testing.T) {
	root := t.TempDir()
	put := func(stamp string, d details) string {
		dir := filepath.Join(root, stamp)
		writeJSON(filepath.Join(dir, "details.json"), d, 0o644)
		return dir
	}
	all := contentOptions(values{}, nil)
	refs := func(ids ...string) (out []postRef) {
		for _, id := range ids {
			out = append(out, postRef{id, "x"})
		}
		return
	}
	put("2026-01-01_00-00-00", details{Complete: true, Content: all, Posts: refs("1", "2", "3"), SavedAt: "2026-01-01T00:00:00Z"})
	now := details{Complete: true, Content: all, Posts: refs("2", "4")}
	dir := put("2026-01-02_00-00-00", now)
	if c := compareSaves(dir, &now); c == nil || c.String() != "1 new, 2 gone since 2026-01-01 00:00" {
		t.Errorf("%+v", c)
	}
	for name, change := range map[string]func(d *details){
		"incomplete": func(d *details) { d.Complete = false }, "limited": func(d *details) { d.Content = contentOptions(values{"posts": "1-5"}, nil) },
		"other options": func(d *details) { d.Content = contentOptions(values{"reposts": "on"}, nil) }, "logged in": func(d *details) { d.Cookies = true },
	} {
		d := now
		change(&d)
		if c := compareSaves(dir, &d); len(c.Gone) != 0 || len(c.New) != 1 {
			t.Errorf("%s: %+v", name, c)
		}
	}
	if contentOptions(values{}, []string{"-o", "x=y"}) != nil {
		t.Error("extra options")
	}
}

func TestPostsPages(t *testing.T) {
	dir := t.TempDir()
	posts := []*post{
		{ID: "b", Author: "A & B", Text: "=SUM(1)", Date: "2026-01-02", data: json.RawMessage(`1`)},
		{ID: "a/../x", Text: "<script>", Date: "2026-01-03", data: json.RawMessage(`2`)},
		{ID: "B", Date: "2026-01-01", Reply: "b", data: json.RawMessage(`3`)},
		{data: json.RawMessage(`4`)},
	}
	made, err := writePosts(dir, "index.html", &details{URL: "javascript:x"}, posts, view{theme: "dark", order: "newest", perPage: 2, export: "csv"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(made, " "); got != "Posts/b.json Posts/a_.._x.json Posts/B-2.json Posts/0004.json index.html index-2.html posts.csv" {
		t.Error(got)
	}
	one, _ := os.ReadFile(filepath.Join(dir, "index.html"))
	two, _ := os.ReadFile(filepath.Join(dir, "index-2.html"))
	if strings.Contains(string(one), "<script") || strings.Contains(string(one), `href="javascript`) || !strings.Contains(string(one), "color-scheme: dark;") ||
		strings.Index(string(one), `id="pa_.._x"`) > strings.Index(string(one), `id="pb"`) || !strings.Contains(string(one), `href="index-2.html">Next`) {
		t.Errorf("%s", one)
	}
	if !strings.Contains(string(two), `href="index.html#pb"`) || !strings.Contains(string(two), "Page 2 of 2") {
		t.Errorf("%s", two)
	}
	if table, _ := os.ReadFile(filepath.Join(dir, "posts.csv")); !strings.Contains(string(table), ",'=SUM(1),") {
		t.Errorf("%s", table)
	}
}

func TestSidecars(t *testing.T) {
	dir := t.TempDir()
	media, meta := filepath.Join(dir, mediaDir), filepath.Join(dir, metaDir)
	for _, p := range []string{"a/info.json", "a/1.jpg.txt", "b/real.txt", "b/1.srt"} {
		writeFile(filepath.Join(media, p), nil, 0o644)
	}
	os.MkdirAll(filepath.Join(media, "empty", "er"), 0o755)
	moveSidecars(media, meta, map[string]*event{filepath.Join(media, "b", "real.txt"): {}})
	for p, want := range map[string]bool{"Metadata/a/info.json": true, "Metadata/a/1.jpg.txt": true, "Media/b/real.txt": true,
		"Media/b/1.srt": true, "Media/a": false, "Media/empty": false} {
		if _, err := os.Stat(filepath.Join(dir, p)); (err == nil) != want {
			t.Error(p)
		}
	}
}

func TestIndexLeavesOtherPagesAlone(t *testing.T) {
	root := t.TempDir()
	mine := filepath.Join(root, "index.html")
	os.WriteFile(mine, []byte("my own page"), 0o644)
	if _, err := writeIndex(root, &store{filepath.Join(root, ".store")}); err == nil {
		t.Error("no error")
	}
	if b, _ := os.ReadFile(mine); string(b) != "my own page" {
		t.Error("overwritten")
	}
	os.Remove(mine)
	for i := 0; i < 2; i++ {
		if _, err := writeIndex(root, &store{filepath.Join(root, ".store")}); err != nil {
			t.Error(err)
		}
	}
}

func TestOldArchiveFolderIsKept(t *testing.T) {
	a := testApp(t)
	if got := a.folder(values{}); got != filepath.Join(a.home, "Archive") {
		t.Error(got)
	}
	os.Mkdir(filepath.Join(a.home, "archive"), 0o755)
	if fi, err := os.Stat(filepath.Join(a.home, "Archive")); err == nil && fi.IsDir() {
		t.Skip("names are not case sensitive here")
	}
	if got := a.folder(values{}); got != filepath.Join(a.home, "archive") {
		t.Error(got)
	}
}

// Two versions of this program can run at the same time.
func TestRemoveOldKeepsWhatIsInUse(t *testing.T) {
	in := &installer{dir: t.TempDir()}
	long := time.Now().Add(-30 * 24 * time.Hour)
	for _, id := range []string{"aaaaaaaaaaaa", "bbbbbbbbbbbb", "cccccccccccc"} {
		dir := filepath.Join(in.dir, "gallery-dl-"+id)
		os.Mkdir(dir, 0o755)
		os.Chtimes(dir, long, long)
	}
	if !inUse(filepath.Join(in.dir, "gallery-dl-aaaaaaaaaaaa")) || inUse(filepath.Join(in.dir, "nothing")) {
		t.Error("inUse")
	}
	in.removeOld("gallery-dl", filepath.Join(in.dir, "gallery-dl-cccccccccccc"))
	left, _ := filepath.Glob(filepath.Join(in.dir, "*"))
	if len(left) != 2 || !strings.HasSuffix(left[0], "aaaa") || !strings.HasSuffix(left[1], "cccc") {
		t.Error(left)
	}
}

// fakeBrowser makes a Firefox profile whose newest cookies are still in the
// file a running browser writes first. It returns a function to change them.
func fakeBrowser(t *testing.T, a *app) func(rows ...string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("uses Linux paths")
	}
	t.Setenv("HOME", a.home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(a.home, ".config"))
	dir := filepath.Join(a.home, ".mozilla", "firefox", "x.default")
	os.MkdirAll(dir, 0o755)
	return func(rows ...string) {
		t.Helper()
		cmd := exec.Command("python3", append([]string{"-c", `
import os, sqlite3, sys
db = sqlite3.connect(sys.argv[1], isolation_level=None)
db.execute("PRAGMA journal_mode=WAL")
db.execute("CREATE TABLE IF NOT EXISTS moz_cookies (name, value, host, path, isSecure, expiry, originAttributes)")
db.execute("PRAGMA wal_checkpoint(TRUNCATE)")
db.execute("DELETE FROM moz_cookies")
for row in sys.argv[2:]:
    host, name, value = row.split("|")
    db.execute("INSERT INTO moz_cookies VALUES (?, ?, ?, '/', 0, 9999999999, '')", (name, value, host))
os._exit(0)  # like a browser that is still running
`, filepath.Join(dir, "cookies.sqlite")}, rows...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		if fileSize(filepath.Join(dir, "cookies.sqlite-wal")) <= 0 {
			t.Fatal("no -wal file")
		}
	}
}

// A site refuses a login, and the browser has a newer one by then.
func TestCookiesAreRenewed(t *testing.T) {
	a := testApp(t)
	setCookies := fakeBrowser(t, a)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := r.Cookie("session")
		if c == nil || c.Value != "good" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte("\xff\xd8\xffpicture"))
	}))
	defer srv.Close()
	mods := t.TempDir()
	tries := filepath.Join(mods, "tries")
	os.WriteFile(filepath.Join(mods, "fixture.py"), []byte(`
from gallery_dl import exception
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
        with open(self.config("tries"), "a") as fp:
            fp.write(str(self.cookies.get("session", domain="127.0.0.1")) + " ")
        data = {"id": 1, "content": "public", "extension": "jpg", "author": {"name": "someone"}}
        yield Message.Directory, "", data
        if self.cookies.get("session", domain="127.0.0.1") != "good":
            raise exception.AuthRequired("authenticated cookies", "feed")
        yield Message.Url, self.groups[0] + "/1.jpg", data
`), 0o644)
	writeFile(filepath.Join(a.home, ".config", "gallery-dl", "config.json"),
		[]byte(fmt.Sprintf(`{"extractor": {"module-sources": [%q, null], "tries": %q}}`, mods, tries)), 0o644)
	save := func() (code int, tried string, saves []string) {
		os.Remove(tries)
		code = a.save(context.Background(), srv.URL+"/feed", values{"browser": "firefox", "mode": "media"}, nil)
		b, _ := os.ReadFile(tries)
		return code, strings.TrimSpace(string(b)), findSaves(filepath.Join(a.home, "Archive"))
	}

	// nothing newer: one try, and what is public is kept
	setCookies("127.0.0.1|session|old", "other.test|session|private")
	if code, tried, saves := save(); code != exitPartial || tried != "old" || len(saves) != 1 {
		t.Errorf("%d %q %v", code, tried, saves)
	}

	setCookies("127.0.0.1|session|good", "other.test|session|private")
	code, tried, saves := save()
	if code != exitOK || tried != "old good" || len(saves) != 2 {
		t.Errorf("%d %q %v", code, tried, saves)
	}
	entries, _ := os.ReadDir(filepath.Dir(saves[0]))
	if len(entries) != 2 {
		t.Errorf("the first try was not cleaned up: %v", entries)
	}
	if got := a.vault.loadCookies("127.0.0.1"); len(got) != 1 || got[0].Value != "good" {
		t.Errorf("stored: %v", got)
	}
	var d details
	readJSON(filepath.Join(saves[0], "details.json"), &d)
	if d.Changes == nil || len(d.Changes.New)+len(d.Changes.Edited) != 0 || !d.Cookies {
		t.Errorf("%+v", d)
	}
	filepath.WalkDir(filepath.Join(a.home, "Archive"), func(p string, e fs.DirEntry, err error) error {
		if b, _ := os.ReadFile(p); strings.Contains(string(b), "private") {
			t.Errorf("a cookie ended up in %s", p)
		}
		return nil
	})

	// the browser forgets everything, as LibreWolf does when it closes
	setCookies()
	a.cookies = nil
	if code, tried, _ := save(); code != exitOK || tried != "good" {
		t.Errorf("%d %q", code, tried)
	}
}

// The same for a page that sends visitors to a login form.
func TestPageCookiesAreRenewed(t *testing.T) {
	a := testApp(t)
	setCookies := fakeBrowser(t, a)
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/page" {
			asked.Add(1)
			if c, _ := r.Cookie("session"); c == nil || c.Value != "good" {
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
		}
		io.WriteString(w, "<title>Members</title>hello")
	}))
	defer srv.Close()
	v := values{"browser": "firefox", "mode": "page"}
	setCookies("127.0.0.1|session|old")
	if code := a.save(context.Background(), srv.URL+"/page", v, nil); code != exitFailed || asked.Load() != 1 {
		t.Errorf("exit %d after %d tries", code, asked.Load())
	}
	setCookies("127.0.0.1|session|good")
	if code := a.save(context.Background(), srv.URL+"/page", v, nil); code != exitOK || asked.Load() != 3 {
		t.Errorf("exit %d after %d tries", code, asked.Load())
	}
	if n := len(findSaves(filepath.Join(a.home, "Archive"))); n != 1 {
		t.Errorf("%d saves", n)
	}
}

// Which cookies are used for a site where the login cookie is known.
func TestKeptLogin(t *testing.T) {
	a := testApp(t)
	a.ui = &ui{quiet: true}
	value := func(all []cookie, name string) string {
		for _, c := range siteCookies(all, "x.com") {
			if c.Name == name {
				return c.Value
			}
		}
		return ""
	}
	browser := func(age time.Duration, c ...cookie) {
		l := &cookieLoad{done: make(chan struct{}), at: time.Now().Add(-age), cookies: c}
		close(l.done)
		a.cookies = map[string]*cookieLoad{"firefox": l}
	}
	v := values{"browser": "firefox"}
	guest := cookie{Name: "guest_id", Value: "g", Domain: ".x.com", Path: "/"}
	other := cookie{Name: "session", Value: "o", Domain: "other.test", Path: "/"}
	token := func(s string) cookie { return cookie{Name: "auth_token", Value: s, Domain: ".x.com", Path: "/"} }

	browser(0, guest, token("one"), other)
	if all, from, _ := a.loadCookies(v, "x.com", false); value(all, "auth_token") != "one" || from.stored {
		t.Error("browser login", all, from)
	}
	// logged out cookies must not replace the kept login
	browser(0, guest, other)
	for i := 0; i < 2; i++ {
		all, from, _ := a.loadCookies(v, "x.com", false)
		if value(all, "auth_token") != "one" || !from.stored || len(siteCookies(all, "other.test")) != 1 {
			t.Error("kept login", all, from)
		}
	}
	// a newer one from the browser does
	browser(0, guest, token("two"))
	a.loadCookies(v, "x.com", false)
	if got := value(a.vault.loadCookies("x.com"), "auth_token"); got != "two" {
		t.Error(got)
	}
	a.vault.saveCookies("x.com", []cookie{{Name: "auth_token", Value: "expired", Domain: ".x.com", Path: "/", Expires: 1000}})
	browser(0, guest)
	if all, from, _ := a.loadCookies(v, "x.com", false); from.stored || value(all, "auth_token") != "" {
		t.Error("expired login used", all)
	}
	if all, _, _ := a.loadCookies(values{"browser": "none"}, "x.com", false); len(all) != 0 {
		t.Error("browser none", all)
	}
}

func TestNeedsLogin(t *testing.T) {
	for msg, want := range map[string]bool{
		"[twitter][error] AuthRequired: authenticated cookies needed to access this timeline": true,
		"[instagram][error] HTTP redirect to login page (https://www.instagram.com/)":         true,
		"[twitter][error] 'Could not authenticate you'":                                       true,
		"[patreon][warning] no 'session_id' cookie set":                                       true,
		"[ytdl][error] ERROR: Sign in to confirm your age. Use --cookies":                     true,
		"[downloader.http][warning] No data received (1/5)":                                   false,
		"[x][error] NotFoundError: Requested user could not be found":                         false,
		"[x][warning] cookies settings are ignored":                                           false,
	} {
		if reNeedsLogin.MatchString(msg) != want {
			t.Error(msg)
		}
	}
	m := &media{logged: map[string]bool{}}
	(&app{ui: &ui{quiet: true}}).mediaEvent(m, &event{Type: "log", Msg: "[twitter][error] 403 Forbidden ()"}, values{"output": "quiet"})
	if !m.denied || m.login {
		t.Error("403")
	}
	own := []cookie{{Name: "auth_token", Value: "x", Domain: ".x.com"}}
	for want, got := range map[string]string{
		"refused your login":     loginHint("x.com", own, cookieSource{browser: "librewolf"}, false),
		"Log in to x.com in":     loginHint("mobile.x.com", nil, cookieSource{browser: "librewolf"}, false),
		"cookies in c.txt":       loginHint("x.com", own, cookieSource{file: "c.txt"}, false),
		"login x.com":            loginHint("x.com", nil, cookieSource{}, true),
		"Choose one with --brow": loginHint("x.com", nil, cookieSource{}, false),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%s: %s", want, got)
		}
	}
}

// Cookies arrive as the browser has them, and only at their own site.
func TestCookieTransport(t *testing.T) {
	var got []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, "other "+r.Header.Get("Cookie"))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Cookie"))
		switch r.URL.Path {
		case "/a":
			w.Header().Add("Set-Cookie", `new="q v"; Path=/`)
			http.Redirect(w, r, "/b", http.StatusFound)
		case "/b":
			http.Redirect(w, r, strings.Replace(other.URL, "127.0.0.1", "localhost", 1), http.StatusFound)
		}
	}))
	defer srv.Close()
	jar := newJar([]cookie{{Name: "g_state", Value: `{"i_l":0,"x":"y"}`, Domain: "127.0.0.1", Path: "/"},
		{Name: "bad", Value: "a\r\nX-Evil: 1", Domain: "127.0.0.1", Path: "/"}})
	resp, err := (&http.Client{Transport: cookieTransport{RoundTripper: http.DefaultTransport, jar: jar}}).Get(srv.URL + "/a")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	want := []string{`g_state={"i_l":0,"x":"y"}`, `g_state={"i_l":0,"x":"y"}; new="q v"`, "other "}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// Saves go to the current folder and share what was downloaded before.
func TestSavesToCurrentFolder(t *testing.T) {
	downloads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads++
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte("\xff\xd8\xffpicture"))
	}))
	defer srv.Close()
	a := testApp(t)
	save := func(v values) {
		t.Helper()
		v["browser"], v["mode"] = "none", "media"
		if code := a.save(context.Background(), srv.URL+"/pic.jpg", v, nil); code != exitOK {
			t.Fatalf("exit %d", code)
		}
	}
	one, two := t.TempDir(), t.TempDir()
	t.Chdir(one)
	save(values{})
	if got := findSaves(one); len(got) != 1 || filepath.Dir(got[0]) != one {
		t.Errorf("one: %v", got)
	}
	if got, _ := os.ReadDir(one); len(got) != 1 {
		t.Errorf("more than the save: %v", got)
	}
	if fileSize(filepath.Join(one, ".store")) >= 0 {
		t.Error("a store in the user's folder")
	}
	// deleted saves can be restored without the site
	os.RemoveAll(one)
	before := downloads
	t.Chdir(two)
	save(values{})
	if len(findSaves(two)) != 1 || downloads != before {
		t.Errorf("%d downloads after %d", downloads, before)
	}
	if a.verify(two) != exitOK {
		t.Error("verify")
	}
	if left, _ := filepath.Glob(filepath.Join(two, ".*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if n, _ := a.store(two).prune(); n != 0 {
		t.Errorf("%d files in use were removed", n)
	}
	// a chosen folder still wins, and one with its own store keeps it
	three := t.TempDir()
	os.Mkdir(filepath.Join(three, ".store"), 0o755)
	if got := a.store(a.folder(values{"folder": three})).dir; got != filepath.Join(three, ".store") {
		t.Error(got)
	}
}

// A failed save must not delete the empty folder the user is in.
func TestFailedSaveKeepsCurrentFolder(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	a := testApp(t)
	here := filepath.Join(t.TempDir(), "mine", "creator")
	os.MkdirAll(here, 0o755)
	t.Chdir(here)
	if code := a.save(context.Background(), srv.URL+"/x", values{"browser": "none", "mode": "page"}, nil); code != exitFailed {
		t.Errorf("exit %d", code)
	}
	if got, err := os.ReadDir(here); err != nil || len(got) != 0 {
		t.Errorf("%v %v", got, err)
	}
	// with folders for site and page, those go and the archive stays
	root := filepath.Join(here, "archive")
	if code := a.save(context.Background(), srv.URL+"/x", values{"browser": "none", "mode": "page", "folder": root}, nil); code != exitFailed {
		t.Errorf("exit %d", code)
	}
	if got, err := os.ReadDir(root); err != nil || len(got) != 0 {
		t.Errorf("%v %v", got, err)
	}
}

// Saves of different pages can lie side by side.
func TestFlatSaves(t *testing.T) {
	root := t.TempDir()
	put := func(dir, link, id string) (string, *details) {
		d := &details{URL: link, SavedAt: "2026-01-01T00:00:00Z", Complete: true, Posts: []postRef{{id, "x"}}}
		dir = filepath.Join(root, dir)
		writeJSON(filepath.Join(dir, "details.json"), d, 0o644)
		return dir, d
	}
	put("2026-01-01_00-00-00", "https://a.test/one", "1")
	put("2026-01-02_00-00-00", "https://a.test/two", "2")
	if dir, d := put("2026-01-03_00-00-00", "https://a.test/three", "3"); compareSaves(dir, d) != nil {
		t.Error("compared with another page")
	}
	dir, d := put("2026-01-04_00-00-00", "https://a.test/one/", "1")
	if c := compareSaves(dir, d); c == nil || len(c.New) != 0 {
		t.Errorf("same page: %+v", c)
	}
	// where version 1.4.0 put them
	put("a.test/four/2026-01-01_00-00-00", "https://a.test/four", "4")
	dir, d = put("2026-01-05_00-00-00", "https://a.test/four", "4")
	if c := compareSaves(dir, d); c == nil || len(c.New) != 0 {
		t.Errorf("old layout: %+v", c)
	}
	writeJSON(filepath.Join(root, "foreign", "details.json"), map[string]string{"a": "b"}, 0o644)
	file, err := writeIndex(root, &store{filepath.Join(root, ".store")})
	b, _ := os.ReadFile(file)
	if err != nil || strings.Count(string(b), "<article>") != 4 || strings.Count(string(b), "<li>") != 6 {
		t.Errorf("%v %s", err, b)
	}
}

// All media is in one folder, so files with the same name must not replace
// or hide each other.
func TestMediaInOneFolder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		if strings.HasSuffix(r.URL.Path, "/2.jpg") { // not what its name says
			w.Write([]byte("\x89PNG\r\n\x1a\n" + r.URL.Path))
			return
		}
		w.Write([]byte("\xff\xd8\xff" + r.URL.Path))
	}))
	defer srv.Close()
	a := testApp(t)
	t.Setenv("XDG_CONFIG_HOME", a.home)
	mods := t.TempDir()
	os.WriteFile(filepath.Join(mods, "fixture.py"), []byte(`
from gallery_dl.extractor.common import Extractor, Message
class FixtureExtractor(Extractor):
    category = "fixture"
    subcategory = "feed"
    directory_fmt = ("{category}", "{user}", "{post}")
    filename_fmt = "{name}.{extension}"
    archive_fmt = "{post}_{name}"
    pattern = r"(https?://127\.0\.0\.1:\d+)/feed"
    example = "http://127.0.0.1:1/feed"
    def items(self):
        for post in (1, 2, 3, 3):
            data = {"post": post, "user": "some/one", "extension": "jpg"}
            yield Message.Directory, "", data
            for name in ("1", "2", "A" if post == 1 else "a", "n"):
                data["name"] = name
                data["extension"] = "" if name == "n" else "jpg"
                yield Message.Url, f"{self.groups[0]}/{post}/{name}.jpg", data
`), 0o644)
	writeFile(filepath.Join(a.home, "gallery-dl", "config.json"), []byte(fmt.Sprintf(`{"extractor": {"module-sources": [%q, null]}}`, mods)), 0o644)
	for _, threads := range []string{"8", "1", "8"} { // the last one reuses files
		if code := a.save(context.Background(), srv.URL+"/feed", values{"browser": "none", "mode": "media", "media-threads": threads}, nil); code != exitOK {
			t.Fatalf("exit %d", code)
		}
		save := findSaves(filepath.Join(a.home, "Archive"))[0]
		contents, names := map[string]bool{}, map[string]bool{}
		files, _ := os.ReadDir(filepath.Join(save, "Media"))
		for _, f := range files {
			b, err := os.ReadFile(filepath.Join(save, "Media", f.Name()))
			if err != nil {
				t.Error(err)
			}
			contents[string(b)], names[strings.ToLower(f.Name())] = true, true
			if fileSize(filepath.Join(save, "Metadata", f.Name()+".json")) < 0 {
				t.Errorf("no metadata for %s", f.Name())
			}
		}
		if len(files) != 12 || len(contents) != 12 || len(names) != 12 || !names["1.jpg"] || !names["1.2.jpg"] || !names["1.3.jpg"] {
			t.Errorf("%s threads: %v %v", threads, files, contents)
		}
		page, _ := os.ReadFile(filepath.Join(save, "index.html"))
		for _, f := range files {
			if !strings.Contains(string(page), `src="Media/`+f.Name()+`"`) {
				t.Errorf("%s is not on the page", f.Name())
			}
		}
	}
}

// Lossy files are replaced by lossless ones under their original names, and
// what was downloaded stays in the store.
func TestLossless(t *testing.T) {
	if exec.Command("python3", "-c", "import PIL").Run() != nil || exec.Command("ffmpeg", "-version").Run() != nil {
		t.Skip("needs Pillow and ffmpeg")
	}
	made := t.TempDir()
	out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=d=1:s=64x48", "-pix_fmt", "yuv420p", filepath.Join(made, "v.mp4")).CombinedOutput()
	if err != nil {
		t.Skip("ffmpeg: ", string(out))
	}
	video, _ := os.ReadFile(filepath.Join(made, "v.mp4"))
	pic := func(shade uint8) *image.RGBA {
		im := image.NewRGBA(image.Rect(0, 0, 40, 30))
		for i := range im.Pix {
			im.Pix[i] = uint8(i)*shade | 3
		}
		return im
	}
	jpg := func(shade uint8) []byte {
		var b bytes.Buffer
		jpeg.Encode(&b, pic(shade), &jpeg.Options{Quality: 60})
		return b.Bytes()
	}
	var b bytes.Buffer
	png.Encode(&b, pic(9))
	files := map[string][]byte{
		"/1/My photo.jpg": jpg(1), "/1/My photo.png": b.Bytes(), "/1/clip.mp4": video, "/1/broken.jpg": []byte("\xff\xd8\xffnot really"),
		"/2/My photo.jpg": jpg(2), "/2/77_ugoira0.jpg": jpg(3), "/2/77_ugoira1.jpg": jpg(4),
	}
	hits := atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write(files[r.URL.Path])
	}))
	defer srv.Close()
	a := testApp(t)
	t.Setenv("XDG_CONFIG_HOME", a.home)
	mods := t.TempDir()
	os.WriteFile(filepath.Join(mods, "fixture.py"), []byte(`
from gallery_dl.extractor.common import Extractor, Message
from gallery_dl import text
class FixtureExtractor(Extractor):
    category = "fixture"
    subcategory = "feed"
    filename_fmt = "{post}_{num}.{extension}"
    archive_fmt = "{post}_{num}"
    pattern = r"(https?://127\.0\.0\.1:\d+)/feed"
    example = "http://127.0.0.1:1/feed"
    def items(self):
        for post, names in ((1, ("My photo.jpg", "My photo.png", "clip.mp4", "broken.jpg")),
                            (2, ("My photo.jpg", "77_ugoira0.jpg", "77_ugoira1.jpg"))):
            yield Message.Directory, "", {"post": post, "content": "post"}
            for num, name in enumerate(names):
                data = text.nameext_from_name(name, {"post": post, "num": num, "content": "post"})
                if "ugoira" in name:
                    data["_ugoira_frame_data"] = [{"file": "0.jpg", "delay": 90}, {"file": "1.jpg", "delay": 200}]
                    data["_ugoira_frame_index"] = num - 1
                yield Message.Url, f"{self.groups[0]}/{post}/{text.quote(name)}", data
`), 0o644)
	writeFile(filepath.Join(a.home, "gallery-dl", "config.json"), []byte(fmt.Sprintf(`{"extractor": {"module-sources": [%q, null]}}`, mods)), 0o644)
	save := func(lossless string) (string, details, map[string]bool) {
		t.Helper()
		if code := a.save(context.Background(), srv.URL+"/feed", values{"browser": "none", "mode": "media", "lossless": lossless}, nil); code != exitOK {
			t.Fatalf("exit %d", code)
		}
		dir := findSaves(filepath.Join(a.home, "Archive"))[0]
		var d details
		readJSON(filepath.Join(dir, "details.json"), &d)
		names := map[string]bool{}
		list, _ := os.ReadDir(filepath.Join(dir, "Media"))
		for _, f := range list {
			names[f.Name()] = true
			if fileSize(filepath.Join(dir, "Metadata", f.Name()+".json")) < 0 {
				t.Errorf("no metadata for %s", f.Name())
			}
		}
		if meta, _ := os.ReadDir(filepath.Join(dir, "Metadata")); len(meta) != len(list) {
			t.Errorf("%d files have %d metadata files", len(list), len(meta))
		}
		if hidden, _ := filepath.Glob(filepath.Join(dir, ".*")); len(hidden) > 0 {
			t.Error("left behind", hidden)
		}
		return dir, d, names
	}

	var dirs []string
	st := a.store(filepath.Join(a.home, "Archive"))
	for range 2 { // the second save takes all of it from the store
		dir, d, names := save("on")
		dirs = append(dirs, dir)
		if len(names) != 6 || !names["My photo.png"] || !names["My photo.jpg.png"] || !names["My photo.2.png"] || !names["clip.mkv"] || !names["broken.jpg"] || !names["77.mkv"] {
			t.Fatal(names)
		}
		shots := map[string]bool{}
		for _, f := range d.Files {
			for _, o := range f.Originals {
				b, err := os.ReadFile(st.object(o.SHA256))
				if err != nil || hashString(string(b)) != o.SHA256 || int64(len(b)) != o.Size {
					t.Error("the download is gone:", o, err)
				}
				if o.Name == "My photo.jpg" || o.Name == "My photo.2.jpg" {
					shots[o.Name] = true
					want, _ := jpeg.Decode(bytes.NewReader(b))
					fp, _ := os.Open(filepath.Join(dir, f.Path))
					got, err := png.Decode(fp)
					fp.Close()
					if err != nil || got.Bounds() != want.Bounds() {
						t.Error(f.Path, err)
					}
				}
			}
			if f.Path == "Media/77.mkv" && len(f.Originals) != 2 {
				t.Error("frames", f.Originals)
			}
		}
		if len(shots) != 2 {
			t.Error("photos", shots)
		}
		page, _ := os.ReadFile(filepath.Join(dir, "index.html"))
		for name := range names {
			if !strings.Contains(string(page), strings.ReplaceAll(name, " ", "%20")) {
				t.Errorf("%s is not on the page", name)
			}
		}
		if a.verify(dir) != exitOK {
			t.Error("verify")
		}
	}
	if n := hits.Load(); n > 9 {
		t.Errorf("%d requests, files were downloaded again", n)
	}

	// a file that already has the right name
	files["/1/clip.mp4"], _ = os.ReadFile(filepath.Join(dirs[0], "Media", "clip.mkv"))
	a.ui.quiet = true
	if code := a.save(context.Background(), srv.URL+"/feed", values{"browser": "none", "mode": "media", "lossless": "full", "refetch": "on"}, nil); code != exitOK {
		t.Fatal("full:", code)
	}
	full := findSaves(filepath.Join(a.home, "Archive"))[0]
	dirs = append(dirs, full)
	if list, _ := filepath.Glob(filepath.Join(full, "Media", "clip*")); len(list) != 1 || filepath.Base(list[0]) != "clip.mkv" {
		t.Error("full:", list)
	}
	if b, _ := os.ReadFile(filepath.Join(full, "Media", "clip.mkv")); !bytes.Contains(b, []byte("FFV1")) || a.verify(full) != exitOK {
		t.Error("full: not FFV1")
	}

	if n, _ := st.prune(); n != 0 {
		t.Error("pruned", n, "files of existing saves")
	}
	dir, _, names := save("off")
	if len(names) != 7 || !names["My photo.jpg"] || !names["clip.mp4"] {
		t.Error("off:", names)
	}
	for _, d := range append(dirs, dir) {
		os.RemoveAll(d)
	}
	st.prune()
	filepath.WalkDir(filepath.Join(st.dir, "objects"), func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			t.Error("not pruned", p)
		}
		return nil
	})
}

// yt-dlp leaves the sound of a video whose picture is larger than max-size.
func TestHalfVideo(t *testing.T) {
	dir := t.TempDir()
	file := func(name string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte("x"), 0o644)
		return p
	}
	half, other, whole := file("A [1].f251.webm"), file("A [1] b.f251.webm"), file("B.mkv")
	m := &media{files: map[string]*event{
		filepath.Join(dir, "A [1].mkv"): {URL: "ytdl:https://a.test/1"},
		whole:                           {URL: "ytdl:https://a.test/2"},
		filepath.Join(dir, "gone.jpg"):  {URL: "https://a.test/3"}, // moved by a postprocessor
	}}
	if n := m.dropHalves(); n != 1 || len(m.failed) != 1 || len(m.files) != 2 || m.status == 0 {
		t.Error(n, m.failed, m.files, m.status)
	}
	if fileSize(half) >= 0 || fileSize(other) < 0 || fileSize(whole) < 0 {
		t.Error("wrong files removed")
	}
}

// The log names every step, but no cookie, password or key in an address.
func TestLog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, `<title>T</title><img src="/a.png?key=s3cret-key"><img src="/gone.png">`)
		case "/a.png":
			w.Header().Set("Content-Type", "image/png")
			io.WriteString(w, "png")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a := testApp(t)
	jar := filepath.Join(a.home, "cookies.txt")
	os.WriteFile(jar, []byte("# Netscape HTTP Cookie File\n127.0.0.1\tFALSE\t/\tFALSE\t0\tsession\ts3cret-cookie\n"), 0o600)
	stderr := os.Stderr
	defer func() { os.Stderr = stderr }()
	run := func(output string) string {
		f, err := os.Create(filepath.Join(a.home, "stderr"))
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = f
		a.ui = &ui{}
		a.ui.level(output)
		a.save(context.Background(), srv.URL+"/?token=s3cret-token", values{"mode": "page", "cookies": jar, "username": "me", "password": "s3cret-password", "output": output}, nil)
		os.Stderr = stderr
		f.Close()
		b, _ := os.ReadFile(f.Name())
		return string(b)
	}
	log := run("verbose")
	for _, want := range []string{"page mode", "1 cookie from", "saving to", "200 OK", "saved a", "failed: " + srv.URL + "/gone.png", "details.json"} {
		if !strings.Contains(log, want) {
			t.Errorf("no %q in the log:\n%s", want, log)
		}
	}
	if strings.Contains(log, "s3cret") {
		t.Errorf("the log gives away a secret:\n%s", log)
	}
	for _, output := range []string{"normal", "quiet"} {
		if log := run(output); log != "" {
			t.Errorf("%s: %s", output, log)
		}
	}
}
