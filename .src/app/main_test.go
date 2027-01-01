package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
		`href="files/site.test_other_s.css"`, `src="files/site.test_other_a.png_x=1_y=2"`,
		`srcset="files/site.test_other_b.png 1x, files/site.test_other_c.png 2x"`,
		`src="files/site.test_other_real.jpg"`, `src="data:,"`, `href="https://site.test/other/p2"`,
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
	if !strings.Contains(out, `src="files/site.test_dir_a.js"`) || !strings.Contains(out, `href="files/site.test_dir_pic.JPG"`) {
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
		"example.com/a":          "https://example.com/a",
		"HTTP://Example.com":     "http://Example.com",
		"abc.onion/x":            "http://abc.onion/x",
		"example.com:8080/a":     "https://example.com:8080/a",
		"localhost:80":           "http://localhost:80",
		"ytdl:https://a.test/v":  "ytdl:https://a.test/v",
		"https://a.test/?q=a b&": "https://a.test/?q=a b&",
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
	saves := findSaves(filepath.Join(a.home, "archive"))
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
	if a.verify(filepath.Join(a.home, "archive")) != exitOK {
		t.Error("verify")
	}
	filepath.WalkDir(filepath.Join(a.home, "archive"), func(p string, e fs.DirEntry, err error) error {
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
	if a.verify(filepath.Join(a.home, "archive")) == exitOK {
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
	if left := findSaves(filepath.Join(a.home, "archive")); len(left) != 0 {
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
	saves := findSaves(filepath.Join(a.home, "archive"))
	for n := 0; n < 30; n++ {
		name := fmt.Sprintf("%02d.jpg", n)
		p0, p1 := filepath.Join(saves[0], "media", "fixture", name), filepath.Join(saves[1], "media", "fixture", name)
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
