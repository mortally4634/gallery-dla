package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/proxy"
)

const defaultUA = "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0"

const honestUA = "Mozilla/5.0 (compatible; gallery-dla/" + version + ")"

var errOnion = errors.New(".onion addresses are only reachable through Tor")

func isOnion(host string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSuffix(host, ".")), ".onion")
}

type netOptions struct {
	tor      string // SOCKS address of a running Tor, empty for direct access
	proxy    string
	timeout  time.Duration
	insecure bool
	family   string // "4", "6" or ""
	threads  int
}

// guard refuses .onion requests outside Tor, redirects included, so the
// address never reaches a DNS server or another proxy.
type guard struct {
	http.RoundTripper
	tor  bool
	idle time.Duration // longest pause in the middle of a response
}

func (g guard) RoundTrip(r *http.Request) (*http.Response, error) {
	if !g.tor && isOnion(r.URL.Hostname()) {
		return nil, errOnion
	}
	if g.idle <= 0 {
		return g.RoundTripper.RoundTrip(r)
	}
	ctx, cancel := context.WithCancel(r.Context())
	resp, err := g.RoundTripper.RoundTrip(r.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	b := &body{ReadCloser: resp.Body, idle: g.idle, cancel: cancel}
	b.timer = time.AfterFunc(g.idle, func() {
		b.stalled.Store(true)
		cancel()
	})
	resp.Body = b
	return resp, nil
}

// body is a response that gives up when the site stops sending.
type body struct {
	io.ReadCloser
	idle    time.Duration
	timer   *time.Timer
	stalled atomic.Bool
	cancel  context.CancelFunc
}

func (b *body) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == nil {
		b.timer.Reset(b.idle)
		return n, nil
	}
	b.timer.Stop()
	if err != io.EOF {
		if b.stalled.Load() {
			err = errors.New("the site stopped sending data")
		}
		err = &cutShort{err}
	}
	return n, err
}

func (b *body) Close() error {
	b.timer.Stop()
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// cutShort is a response that ended early. Asking again may help.
type cutShort struct{ error }

func (e *cutShort) Unwrap() error { return e.error }

func isCutShort(err error) bool {
	var e *cutShort
	return errors.As(err, &e)
}

func newTransport(o netOptions) (http.RoundTripper, error) {
	dialer := &net.Dialer{Timeout: o.timeout, KeepAlive: 30 * time.Second}
	t := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   o.threads,
		MaxConnsPerHost:       o.threads,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   o.timeout,
		ResponseHeaderTimeout: o.timeout,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: o.insecure},
		Proxy:                 http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network+o.family, addr)
		},
	}
	if o.tor != "" {
		// a fresh user name gives each save its own circuit
		socks, err := proxy.SOCKS5("tcp", o.tor, &proxy.Auth{User: isolation(), Password: "x"}, dialer)
		if err != nil {
			return nil, err
		}
		t.Proxy = nil
		t.DialContext = socks.(proxy.ContextDialer).DialContext
	} else if o.proxy != "" {
		u, err := url.Parse(o.proxy)
		if err != nil || u.Host == "" {
			if u, err = url.Parse("http://" + o.proxy); err != nil {
				return nil, fmt.Errorf("bad proxy address: %w", err)
			}
		}
		t.Proxy = http.ProxyURL(u)
	}
	return guard{t, o.tor != "", o.timeout}, nil
}

func isolation() string {
	b := make([]byte, 6)
	rand.Read(b)
	return "gdla-" + hex.EncodeToString(b)
}

// torProcess is a Tor client started by this program.
type torProcess struct {
	mu   sync.Mutex
	addr string
	cmd  *exec.Cmd
}

// ensure returns the SOCKS address of a working Tor, starting one if needed.
func (t *torProcess) ensure(ctx context.Context, port int, status func(string)) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.addr != "" && speaksSOCKS(t.addr) {
		return t.addr, nil
	}
	ports := []int{9050, 9150} // tor service, Tor Browser
	if port != 0 {
		ports = []int{port}
	}
	for _, p := range ports {
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(p))
		if speaksSOCKS(addr) {
			return addr, nil
		}
	}
	bin := findTor()
	if bin == "" {
		return "", errors.New("Tor is not running or installed. " + torHint())
	}
	return t.start(ctx, bin, status)
}

func speaksSOCKS(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err != nil {
		return false
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	reply := make([]byte, 2)
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		return false
	}
	_, err = io.ReadFull(c, reply)
	return err == nil && reply[0] == 5
}

func (t *torProcess) start(ctx context.Context, bin string, status func(string)) (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := l.Addr().String()
	l.Close()

	base, err := dataDir()
	if err != nil {
		return "", err
	}
	data := filepath.Join(base, "tor-state")
	if err := os.MkdirAll(data, 0o700); err != nil {
		return "", err
	}
	rc := filepath.Join(data, "torrc")
	if err := os.WriteFile(rc, nil, 0o600); err != nil {
		return "", err
	}
	cmd := exec.Command(bin, "-f", rc, "--defaults-torrc", rc,
		"--SocksPort", addr, "--DataDirectory", filepath.Join(data, "data"),
		"--ClientOnly", "1", "--Log", "notice stdout",
		"--__OwningControllerProcess", strconv.Itoa(os.Getpid()))
	// Tor Browser's copy needs the libraries next to it
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+filepath.Dir(bin)+
		string(os.PathListSeparator)+os.Getenv("LD_LIBRARY_PATH"))
	detach(cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("could not start Tor: %w", err)
	}

	ready := make(chan error, 1)
	go func() {
		last := ""
		sent := false
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			line := sc.Text()
			if i := strings.Index(line, "Bootstrapped "); i >= 0 {
				status("starting Tor: " + line[i+13:])
				if strings.Contains(line, "Bootstrapped 100%") && !sent {
					sent = true
					ready <- nil
				}
			} else if strings.Contains(line, "[warn]") || strings.Contains(line, "[err]") {
				last = line
			}
		}
		if !sent {
			ready <- fmt.Errorf("Tor stopped. %s", last)
		}
		cmd.Wait()
	}()
	select {
	case err = <-ready:
	case <-ctx.Done():
		err = ctx.Err()
	case <-time.After(3 * time.Minute):
		err = errors.New("Tor could not connect within 3 minutes")
	}
	if err != nil {
		cmd.Process.Kill()
		return "", err
	}
	t.addr, t.cmd = addr, cmd
	return addr, nil
}

func (t *torProcess) stop() {
	if t.cmd != nil {
		t.cmd.Process.Kill()
	}
}

func findTor() string {
	if in, err := newInstaller(); err == nil && in.has(in.tor()) {
		name := "tor"
		if runtime.GOOS == "windows" {
			name = "tor.exe"
		}
		return filepath.Join(in.path(in.tor()), "tor", name)
	}
	if p, err := exec.LookPath("tor"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, p := range []string{
		"/opt/homebrew/bin/tor", "/usr/local/bin/tor", "/usr/sbin/tor",
		"/Applications/Tor Browser.app/Contents/MacOS/Tor/tor",
		filepath.Join(home, ".local/share/torbrowser/tbb", "x86_64", "tor-browser/Browser/TorBrowser/Tor/tor"),
		filepath.Join(home, "tor-browser/Browser/TorBrowser/Tor/tor"),
		filepath.Join(home, "Desktop", "Tor Browser", "Browser", "TorBrowser", "Tor", "tor.exe"),
	} {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

func torHint() string {
	return "Download it with: " + selfCommand() + " setup, or open Tor Browser"
}

// fetchError describes an unusable response.
type fetchError struct {
	status int
	msg    string
}

func (e *fetchError) Error() string { return e.msg }

type logKey struct{}

// withLog makes get report its retries.
func withLog(ctx context.Context, log func(part, format string, args ...any)) context.Context {
	return context.WithValue(ctx, logKey{}, log)
}

// retryAfter reads how long a server wants to be left alone.
func retryAfter(h http.Header) (time.Duration, bool) {
	s := h.Get("Retry-After")
	if secs, err := strconv.ParseFloat(s, 64); err == nil && secs >= 0 && secs < 1e9 {
		return time.Duration(secs * float64(time.Second)), true
	}
	if t, err := http.ParseTime(s); err == nil {
		return max(time.Until(t), 0), true
	}
	return 0, false
}

// get sends a request, retrying temporary failures. Waiting for a server that
// limits requests does not count as a try.
func get(ctx context.Context, c *http.Client, addr string, header http.Header, retries int) (*http.Response, error) {
	lim, _ := ctx.Value(limitKey{}).(*limits)
	if lim == nil {
		lim = &limits{}
	}
	patience, ok := ctx.Value(patienceKey{}).(time.Duration)
	if !ok {
		patience = 2 * time.Minute
	}
	log, _ := ctx.Value(logKey{}).(func(string, string, ...any))
	if log == nil {
		log = func(string, string, ...any) {}
	}
	host := ""
	if u, err := url.Parse(addr); err == nil {
		host = u.Host
	}
	var waited time.Duration
	limited := 0
	for try := 0; ; try++ {
		if err := lim.wait(ctx, host); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, "GET", addr, nil)
		if err != nil {
			return nil, err
		}
		req.Header = header.Clone()
		resp, err := c.Do(req)
		wait := time.Duration(500<<min(try, 5)) * time.Millisecond
		if err == nil {
			code := resp.StatusCode
			if code < 400 {
				return resp, nil
			}
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			err = &fetchError{code, describeStatus(resp, body)}
			if code != 429 && code < 500 || isChallenge(resp, body) {
				return nil, err
			}
			asked, told := retryAfter(resp.Header)
			if code == 429 || told {
				limited++
				wait = 5 * time.Second << min(limited-1, 7)
				if told {
					wait = max(asked, time.Second<<min(limited-1, 6))
				}
				if retries == 0 || waited+wait > patience {
					return nil, err
				}
				waited += wait
				log("wait", "%s wants a pause of %s", resp.Request.URL.Host, wait.Round(time.Second))
				lim.block(host, wait)
				lim.block(resp.Request.URL.Host, wait)
				try--
				continue
			}
		} else if errors.Is(err, errOnion) || ctx.Err() != nil || permanent(err) {
			return nil, err
		}
		if try >= retries {
			return nil, err
		}
		log("retry", "%s in %s, try %d of %d: %s", logURL(addr), wait.Round(100*time.Millisecond), try+1, retries, explain(err))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

func permanent(err error) bool {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	return errors.As(err, &dns) && dns.IsNotFound || errors.As(err, &cert)
}

func isChallenge(resp *http.Response, body []byte) bool {
	return resp.Header.Get("Cf-Mitigated") == "challenge" ||
		bytes.Contains(body, []byte("_cf_chl_opt")) ||
		bytes.Contains(body, []byte(`id="anubis_challenge"`)) ||
		resp.StatusCode >= 400 && bytes.Contains(body, []byte("ddos-guard"))
}

func describeStatus(resp *http.Response, body []byte) string {
	msg := "the site answered " + resp.Status
	switch {
	case isChallenge(resp, body):
		msg += " (a browser check that only a real browser can pass)"
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		msg += " (it may need a login)"
	}
	return msg
}

// explain shortens Go's nested network errors.
func explain(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	var dns *net.DNSError
	switch {
	case errors.Is(err, errOnion):
		return errOnion.Error()
	case errors.As(err, &dns):
		return "no such site: " + dns.Name
	case errors.Is(err, context.Canceled):
		return "stopped"
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	}
	return err.Error()
}
