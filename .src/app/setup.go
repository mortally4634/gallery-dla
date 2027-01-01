package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// dist holds gallery-dl's source (engine.tar.gz) and the pinned first-run
// downloads (requirements.json), both written by build.py.
//
//go:embed dist
var dist embed.FS

type download struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// component is a folder filled from one or more downloads. Its name contains
// their checksum, so a new version never mixes with an old one.
type component struct {
	name  string
	why   string
	files []download
	skip  *regexp.Regexp
}

type installer struct {
	dir  string
	reqs struct {
		Python   map[string]download `json:"python"`
		Packages []download          `json:"packages"`
		Video    []download          `json:"yt-dlp"`
		Deno     map[string]download `json:"deno"`
		Tor      map[string]download `json:"tor"`
		Images   map[string]download `json:"pillow"`
		FFmpeg   map[string]download `json:"ffmpeg"`
	}
}

// Parts of Python that gallery-dl never uses.
var unusedPython = regexp.MustCompile(`(?i)^python/(include|share|tcl|libs|lib/((tcl|tk|itcl|thread)\d[^/]*|pkgconfig)|(lib/python3\.\d+|lib)/(test|idlelib|tkinter|turtledemo|ensurepip|lib2to3|site-packages))(/|$)`)

// dataDir is where first-run downloads are kept.
func dataDir() (string, error) {
	if dir := os.Getenv("GALLERY_DLA_DATA"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "windows":
		if dir := os.Getenv("LocalAppData"); dir != "" {
			return filepath.Join(dir, "gallery-dla"), nil
		}
		return filepath.Join(home, "AppData", "Local", "gallery-dla"), nil
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "gallery-dla"), nil
	}
	if dir := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "gallery-dla"), nil
	}
	return filepath.Join(home, ".local", "share", "gallery-dla"), nil
}

func newInstaller() (*installer, error) {
	dir, err := dataDir()
	if err != nil {
		return nil, err
	}
	in := &installer{dir: dir}
	b, err := dist.ReadFile("dist/requirements.json")
	if err != nil {
		return nil, err
	}
	return in, json.Unmarshal(b, &in.reqs)
}

func (in *installer) python() component {
	return component{"python", "runs gallery-dl: 250+ sites, browser cookies",
		[]download{in.reqs.Python[platform()]}, unusedPython}
}

func (in *installer) packages() component {
	return component{"packages", "needed by gallery-dl", in.reqs.Packages, nil}
}

func (in *installer) video() component {
	return component{"yt-dlp", "video sites", in.reqs.Video, nil}
}

func (in *installer) deno() component {
	return component{"deno", "best quality on YouTube", []download{in.reqs.Deno[platform()]}, nil}
}

func (in *installer) tor() component {
	return component{"tor", ".onion links", []download{in.reqs.Tor[platform()]},
		regexp.MustCompile(`^(debug|docs)/`)}
}

func (in *installer) images() component {
	return component{"pillow", "lossless images", []download{in.reqs.Images[platform()]}, nil}
}

func (in *installer) ffmpeg() component {
	return component{"ffmpeg", "best quality and lossless videos", []download{in.reqs.FFmpeg[platform()]}, nil}
}

// systemFFmpeg tells if ffmpeg is installed and runs.
var systemFFmpeg = sync.OnceValue(func() bool {
	p, err := exec.LookPath("ffmpeg")
	return err == nil && exec.Command(p, "-version").Run() == nil
})

// hasFFmpeg tells if the engine will find an ffmpeg.
func hasFFmpeg() bool {
	if systemFFmpeg() {
		return true
	}
	in, err := newInstaller()
	return err == nil && in.has(in.ffmpeg())
}

// nameFFmpeg gives the program from the Python package its usual name.
func nameFFmpeg(dir string) error {
	found, _ := filepath.Glob(filepath.Join(globEscape(dir), "imageio_ffmpeg", "binaries", "ffmpeg-*"))
	if len(found) != 1 {
		return errors.New("the download has no ffmpeg in it")
	}
	dest := filepath.Join(dir, "ffmpeg"+filepath.Ext(found[0]))
	if runtime.GOOS != "windows" {
		dest = filepath.Join(dir, "ffmpeg") // the rest is a version number
	}
	if err := os.Rename(found[0], dest); err != nil {
		return err
	}
	return os.Chmod(dest, 0o755)
}

func platform() string { return runtime.GOOS + "/" + runtime.GOARCH }

func (c component) id() string {
	var sums strings.Builder
	for _, f := range c.files {
		sums.WriteString(f.SHA256)
	}
	return c.name + "-" + hashString(sums.String())[:12]
}

func (c component) size() (n int64) {
	for _, f := range c.files {
		n += f.Size
	}
	return
}

func (c component) title() string {
	if c.name == "packages" {
		return "Python packages"
	}
	return c.files[0].Name
}

func (in *installer) path(c component) string { return filepath.Join(in.dir, c.id()) }

func (in *installer) has(c component) bool {
	return inUse(in.path(c))
}

// inUse tells if a component's folder exists, and marks it as used now.
func inUse(dir string) bool {
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return false
	}
	now := time.Now()
	os.Chtimes(dir, now, now)
	return true
}

// missing lists what setup would download.
func (in *installer) missing() (out []component) {
	list := []component{in.python(), in.packages(), in.video(), in.images(), in.tor()}
	if !systemFFmpeg() {
		list = append(list, in.ffmpeg())
	}
	if name, _ := systemJS(); name == "" {
		list = append(list, in.deno())
	}
	for _, c := range list {
		if !in.has(c) {
			out = append(out, c)
		}
	}
	return
}

// systemJS finds an installed JavaScript runtime new enough for yt-dlp.
var systemJS = sync.OnceValues(func() (name, path string) {
	for _, js := range []struct {
		name  string
		major int
	}{{"deno", 2}, {"node", 22}} {
		p, err := exec.LookPath(js.name)
		if err != nil {
			continue
		}
		out, err := exec.Command(p, "--version").Output()
		if err != nil {
			continue
		}
		digits := strings.TrimLeft(string(out), "denov ")
		major, _, _ := strings.Cut(digits, ".")
		if n, _ := strconv.Atoi(major); n >= js.major {
			return js.name, p
		}
	}
	return "", ""
})

func jsRuntime() map[string]string {
	if name, path := systemJS(); name != "" {
		return map[string]string{name: path}
	}
	if in, err := newInstaller(); err == nil && in.has(in.deno()) {
		exe := "deno"
		if runtime.GOOS == "windows" {
			exe = "deno.exe"
		}
		return map[string]string{"deno": filepath.Join(in.path(in.deno()), exe)}
	}
	return nil
}

// install downloads, checks and unpacks components. Each one is moved into
// place as a whole, so a stopped setup leaves nothing half done.
func (in *installer) install(ctx context.Context, client *http.Client, list []component, got *atomic.Int64) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := os.MkdirAll(in.dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(in.dir, "setup-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	var wg sync.WaitGroup
	errs := make([]error, len(list))
	for i, c := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dest := filepath.Join(tmp, c.id())
			for n, f := range c.files {
				file := filepath.Join(tmp, fmt.Sprintf("%s.%d", c.id(), n))
				err := fetchChecked(ctx, client, f, file, got)
				if err == nil {
					if strings.HasSuffix(f.URL, ".whl") || strings.HasSuffix(f.URL, ".zip") {
						err = unzip(file, dest)
					} else {
						err = untarFile(file, dest, c.skip)
					}
				}
				if err != nil {
					errs[i] = fmt.Errorf("%s: %s", f.Name, explain(err))
					cancel()
					return
				}
			}
			if c.name == "ffmpeg" {
				if err := nameFFmpeg(dest); err != nil {
					errs[i] = err
					cancel()
					return
				}
			}
			if err := os.Rename(dest, in.path(c)); err != nil && !in.has(c) {
				errs[i] = err
			}
		}()
	}
	wg.Wait()
	// report the cause, not the downloads it cancelled
	for _, err := range errs {
		if err != nil && !strings.HasSuffix(err.Error(), ": stopped") {
			return err
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, c := range list {
		in.removeOld(c.name, in.path(c))
	}
	return nil
}

// removeOld deletes other versions of a component, except those used in the
// last week: another version of this program may be running from them.
func (in *installer) removeOld(name, keep string) {
	old, _ := filepath.Glob(filepath.Join(in.dir, name+"-????????????"))
	for _, dir := range old {
		if fi, err := os.Stat(dir); dir != keep && err == nil && time.Since(fi.ModTime()) > 7*24*time.Hour {
			os.RemoveAll(dir)
		}
	}
}

func fetchChecked(ctx context.Context, client *http.Client, d download, dest string, got *atomic.Int64) error {
	resp, err := get(ctx, client, d.URL, http.Header{"User-Agent": {"gallery-dla"}}, 3)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h, counter{got}), io.LimitReader(resp.Body, d.Size+1))
	if err1 := f.Close(); err == nil {
		err = err1
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != d.SHA256 {
		err = errors.New("the download does not match its checksum and was not used")
	}
	return err
}

func untarFile(path, dir string, skip *regexp.Regexp) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return untar(f, dir, skip)
}

func untar(r io.Reader, dir string, skip *regexp.Regexp) error {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(h.Name, "./")
		if h.Typeflag == tar.TypeDir || skip != nil && skip.MatchString(name) {
			continue
		}
		dest, err := inside(dir, name)
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeReg:
			err = writeStream(dest, tr, os.FileMode(h.Mode)&0o755|0o600)
		case tar.TypeSymlink:
			if _, err = inside(dir, filepath.ToSlash(filepath.Join(filepath.Dir(name), h.Linkname))); err == nil && !filepath.IsAbs(h.Linkname) {
				err = os.Symlink(h.Linkname, dest)
			}
		}
		if err != nil {
			return err
		}
	}
}

func unzip(path, dir string) error {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() {
			continue
		}
		dest, err := inside(dir, zf.Name)
		if err != nil {
			return err
		}
		r, err := zf.Open()
		if err != nil {
			return err
		}
		err = writeStream(dest, r, zf.Mode()&0o111|0o644)
		r.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// inside joins an archive path to dir, refusing any that would leave it.
func inside(dir, name string) (string, error) {
	local := filepath.FromSlash(name)
	if !filepath.IsLocal(local) {
		return "", fmt.Errorf("unexpected path %q in archive", name)
	}
	dest := filepath.Join(dir, local)
	return dest, os.MkdirAll(filepath.Dir(dest), 0o755)
}

func writeStream(dest string, r io.Reader, mode os.FileMode) error {
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if err1 := f.Close(); err == nil {
		err = err1
	}
	return err
}

// unpackEngine writes the built-in copy of gallery-dl to disk, once per
// version.
func (in *installer) unpackEngine() (string, error) {
	f, err := dist.Open("dist/engine.tar.gz")
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	dir := filepath.Join(in.dir, "gallery-dl-"+hex.EncodeToString(h.Sum(nil))[:12])
	if inUse(dir) {
		return dir, nil
	}
	if err := os.MkdirAll(in.dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(in.dir, "setup-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	f2, err := dist.Open("dist/engine.tar.gz")
	if err != nil {
		return "", err
	}
	defer f2.Close()
	out := filepath.Join(tmp, "engine")
	if err := untar(f2, out, nil); err != nil {
		return "", err
	}
	if err := os.Rename(out, dir); err != nil {
		if fi, err1 := os.Stat(dir); err1 != nil || !fi.IsDir() {
			return "", err
		}
	}
	in.removeOld("gallery-dl", dir)
	return dir, nil
}

// setup offers to download what is missing. Unless force is set, it asks
// only once. It reports whether gallery-dl can be used.
func (a *app) setup(c *console, force, yes bool) bool {
	if os.Getenv("GALLERY_DLA_SRC") != "" {
		return true
	}
	in, err := newInstaller()
	if err != nil {
		a.ui.fail("%v", err)
		return false
	}
	usable := func() bool { return in.has(in.python()) && in.has(in.packages()) }
	list := in.missing()
	if len(list) == 0 {
		if force {
			a.ui.print("  everything is already set up")
		}
		return true
	}
	declined := filepath.Join(in.dir, "declined")
	answer, _ := os.ReadFile(declined)
	var ids []string
	var total int64
	for _, comp := range list {
		ids = append(ids, comp.id())
		total += comp.size()
	}
	asked := strings.Join(ids, " ")
	if !force && (string(answer) == asked || c == nil) {
		return usable()
	}

	a.ui.print(a.ui.bold("These are needed and will be downloaded once"))
	for _, comp := range list {
		host := ""
		if u, err := url.Parse(comp.files[0].URL); err == nil {
			host = u.Hostname()
		}
		a.ui.print(fmt.Sprintf("  %-17s %7s  %s %s", comp.title(), formatBytes(comp.size()), comp.why, a.ui.dim("("+host+")")))
	}
	a.ui.print("They go to " + in.dir)
	if !yes {
		line, err := c.read(fmt.Sprintf("Download %s now? [Y/n] ", formatBytes(total)), false)
		if err != nil {
			return false
		}
		if l := strings.ToLower(line); l != "" && l != "y" && l != "yes" {
			os.MkdirAll(in.dir, 0o755)
			os.WriteFile(declined, []byte(asked), 0o644)
			a.ui.print("  Skipped. Pages can be saved, but without gallery-dl's media and browser cookies.\n  To download later, run: " + selfCommand() + " setup")
			return usable()
		}
	}

	ctx, stop := notifyInterrupt()
	defer stop()
	transport, _ := newTransport(netOptions{timeout: 30 * time.Second, threads: 8})
	var got atomic.Int64
	done := a.ui.watch(func() string {
		n := got.Load()
		if n >= total {
			return "  unpacking..."
		}
		return fmt.Sprintf("  downloading %s of %s", formatBytes(n), formatBytes(total))
	})
	err = in.install(ctx, &http.Client{Transport: transport}, list, &got)
	if err == nil {
		err = a.precompile()
	}
	done()
	if err != nil {
		a.ui.fail("setup did not finish: %v", err)
		return usable()
	}
	os.Remove(declined)
	a.ui.print("  " + a.ui.green("ready"))
	return true
}

// precompile makes later starts faster, and checks that gallery-dl runs.
func (a *app) precompile() error {
	for _, mode := range []string{"compile", "flags"} {
		cmd, err := a.eng.cmd(mode)
		if err != nil {
			return err
		}
		var stderr tail
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil && mode == "flags" {
			return fmt.Errorf("gallery-dl does not start: %v %s", err, stderr.last())
		}
	}
	return nil
}
