package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
)

// cookie is one browser cookie, as exchanged with the engine.
type cookie struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	Domain  string `json:"domain"`
	Path    string `json:"path"`
	Secure  bool   `json:"secure"`
	Expires int64  `json:"expires"`
}

type login struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// vault is the .credentials folder. Nothing in it is ever copied to a save.
type vault struct{ dir string }

func (v vault) init() error {
	if err := os.MkdirAll(filepath.Join(v.dir, "cookies"), 0o700); err != nil {
		return err
	}
	os.Chmod(v.dir, 0o700)
	ignore := filepath.Join(v.dir, ".gitignore")
	if fileSize(ignore) < 0 {
		return os.WriteFile(ignore, []byte("*\n"), 0o600)
	}
	return nil
}

// site reduces a host to the domain its owner registered.
func site(host string) string {
	host = strings.ToLower(strings.Trim(host, "."))
	if net.ParseIP(host) != nil {
		return host
	}
	if s, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
		return s
	}
	return host
}

// siteCookies picks the cookies belonging to the same site as host.
func siteCookies(all []cookie, host string) []cookie {
	want := site(host)
	now := time.Now().Unix()
	var out []cookie
	for _, c := range all {
		if site(c.Domain) == want && (c.Expires == 0 || c.Expires > now) {
			out = append(out, c)
		}
	}
	return out
}

var errLogin = errors.New("the site asks for a login first")

// loginOf returns what identifies a login among a site's own cookies. It is
// empty if there is none. Where the login cookie is not known, any cookie
// may be the one.
func loginOf(own []cookie, host string) string {
	name := findRule(host).login
	var out []string
	for _, c := range own {
		if c.Value != "" && (name == "" || c.Name == name) {
			out = append(out, c.Domain+"\t"+c.Path+"\t"+c.Name+"\t"+c.Value)
		}
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

func (v vault) cookieFile(host string) string {
	return filepath.Join(v.dir, "cookies", unsafeName.ReplaceAllString(site(host), "_")+".txt")
}

// saveCookies remembers a site's cookies in the common cookies.txt format.
func (v vault) saveCookies(host string, cookies []cookie) error {
	if len(cookies) == 0 {
		return nil
	}
	if err := v.init(); err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("# Netscape HTTP Cookie File\n")
	yes := map[bool]string{true: "TRUE", false: "FALSE"}
	for _, c := range cookies {
		if strings.ContainsAny(c.Name+c.Value+c.Domain+c.Path, "\t\r\n") {
			continue
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n", c.Domain,
			yes[strings.HasPrefix(c.Domain, ".")], c.Path, yes[c.Secure], c.Expires, c.Name, c.Value)
	}
	return writeFile(v.cookieFile(host), []byte(b.String()), 0o600)
}

func (v vault) loadCookies(host string) []cookie {
	c, _ := readCookieFile(v.cookieFile(host))
	return c
}

func readCookieFile(path string) ([]cookie, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []cookie
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := strings.TrimPrefix(sc.Text(), "#HttpOnly_")
		p := strings.Split(line, "\t")
		if strings.HasPrefix(line, "#") || len(p) != 7 {
			continue
		}
		exp, _ := strconv.ParseInt(p[4], 10, 64)
		out = append(out, cookie{p[5], p[6], p[0], p[2], p[3] == "TRUE", exp})
	}
	return out, sc.Err()
}

func (v vault) loginFile() string { return filepath.Join(v.dir, "logins.json") }

func (v vault) login(host string) *login {
	all := map[string]login{}
	readJSON(v.loginFile(), &all)
	if l, ok := all[site(host)]; ok {
		return &l
	}
	return nil
}

func (v vault) saveLogin(host string, l login) error {
	if err := v.init(); err != nil {
		return err
	}
	all := map[string]login{}
	if err := readJSON(v.loginFile(), &all); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("%s is damaged: %w", v.loginFile(), err)
	}
	if all[site(host)] == l {
		return nil
	}
	all[site(host)] = l
	return writeJSON(v.loginFile(), all, 0o600)
}

// newJar holds the page's own cookies. Other sites the page loads files from
// get none.
func newJar(cookies []cookie) http.CookieJar {
	jar, _ := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	fillJar(jar, cookies)
	return jar
}

func fillJar(jar http.CookieJar, cookies []cookie) {
	for _, c := range cookies {
		host := strings.TrimPrefix(c.Domain, ".")
		hc := &http.Cookie{Name: c.Name, Value: c.Value, Path: c.Path, Secure: c.Secure}
		if host != c.Domain {
			hc.Domain = host
		}
		jar.SetCookies(&url.URL{Scheme: "https", Host: host, Path: "/"}, []*http.Cookie{hc})
	}
}

// cookieTransport sends cookies the way browsers do. Go's own client removes
// characters like quotes from them, which can break a login.
type cookieTransport struct {
	http.RoundTripper
	jar http.CookieJar
	set func(*url.URL, []*http.Cookie) // told about new cookies, may be nil
}

func (t cookieTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var parts []string
	for _, c := range t.jar.Cookies(req.URL) {
		value := c.Value
		if c.Quoted {
			value = `"` + value + `"`
		}
		if !strings.ContainsFunc(c.Name+value, func(r rune) bool { return r < ' ' || r == 0x7f || r == ';' }) {
			parts = append(parts, c.Name+"="+value)
		}
	}
	if len(parts) > 0 {
		req = req.Clone(req.Context()) // the client must not pass them on to other sites
		req.Header.Set("Cookie", strings.Join(parts, "; "))
	}
	resp, err := t.RoundTripper.RoundTrip(req)
	if err == nil {
		if set := resp.Cookies(); len(set) > 0 {
			t.jar.SetCookies(req.URL, set)
			if t.set != nil {
				t.set(req.URL, set)
			}
		}
	}
	return resp, err
}
