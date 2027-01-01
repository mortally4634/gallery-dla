package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// engine runs gallery-dl as a separate program, with the Python runtime
// downloaded by setup.
type engine struct {
	mu      sync.Mutex
	command []string
	env     []string
}

var errNoEngine = errors.New("gallery-dl is not set up yet")

// find locates everything needed to run gallery-dl.
func (e *engine) find() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.command != nil {
		return nil
	}
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PYTHON") {
			env = append(env, kv)
		}
	}
	if src := os.Getenv("GALLERY_DLA_SRC"); src != "" { // development
		e.env = append(env, "PYTHONPATH="+filepath.Join(src, "gallery-dl"))
		e.command = []string{"python3", "-B", filepath.Join(src, "engine", "gdla_engine.py")}
		return nil
	}
	dirs, err := newInstaller()
	if err != nil {
		return err
	}
	if !dirs.has(dirs.python()) || !dirs.has(dirs.packages()) {
		return errNoEngine
	}
	engineDir, err := dirs.unpackEngine()
	if err != nil {
		return fmt.Errorf("could not unpack gallery-dl: %w", err)
	}
	python := filepath.Join(dirs.path(dirs.python()), "python", "bin", "python3")
	if runtime.GOOS == "windows" {
		python = filepath.Join(dirs.path(dirs.python()), "python", "python.exe")
	}
	lib := dirs.path(dirs.packages())
	for _, c := range []component{dirs.video(), dirs.images()} {
		if dirs.has(c) {
			lib += string(os.PathListSeparator) + dirs.path(c)
		}
	}
	if c := dirs.ffmpeg(); !systemFFmpeg() && dirs.has(c) {
		env = addPath(env, dirs.path(c))
	}
	e.env = append(env, "GDLA_LIB="+lib)
	e.command = []string{python, "-I", "-B", filepath.Join(engineDir, "gdla_engine.py")}
	return nil
}

// addPath lets the engine and its helpers find programs in dir.
func addPath(env []string, dir string) []string {
	for i, kv := range env {
		if key, val, _ := strings.Cut(kv, "="); strings.EqualFold(key, "PATH") {
			env[i] = key + "=" + dir + string(os.PathListSeparator) + val
			return env
		}
	}
	return append(env, "PATH="+dir)
}

func (e *engine) cmd(args ...string) (*exec.Cmd, error) {
	if err := e.find(); err != nil {
		return nil, err
	}
	cmd := exec.Command(e.command[0], append(e.command[1:len(e.command):len(e.command)], args...)...)
	cmd.Env = e.env
	return cmd, nil
}

// cookies reads all cookies of a browser.
func (e *engine) cookies(browser string) ([]cookie, error) {
	cmd, err := e.cmd("cookies", browser)
	if err != nil {
		return nil, err
	}
	detach(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var reply struct {
		Cookies []cookie `json:"cookies"`
		Error   string   `json:"error"`
	}
	if err := json.Unmarshal(out, &reply); err != nil {
		return nil, err
	}
	if reply.Error != "" {
		return nil, errors.New(reply.Error)
	}
	return reply.Cookies, nil
}

// mediaJob is what the engine needs to know about one save. It is sent over
// a pipe, so logins do not show up in process lists.
type mediaJob struct {
	URL         string   `json:"url"`
	Dir         string   `json:"dir"`
	Args        []string `json:"args"`
	Threads     int      `json:"threads"`
	Store       string   `json:"store"`
	Refetch     bool     `json:"refetch"`
	Proxy       string   `json:"proxy,omitempty"`
	Tor         bool     `json:"tor"`
	Cookies     []cookie `json:"cookies"`
	Login       *login   `json:"login,omitempty"`
	Cache       string   `json:"cache"`
	Ignore      []string `json:"ignore"`
	UserArchive bool     `json:"user_archive"`
	Replies     bool     `json:"replies"`
	// what to keep of feeds, and which of it the user has set
	Feed      map[string]string `json:"feed"`
	Given     []string          `json:"given"`
	StopAfter int               `json:"stop_after"`
	Metadata  string            `json:"metadata,omitempty"` // folder for a .json per file
	// JavaScript runtime for yt-dlp, by name
	JS map[string]string `json:"js,omitempty"`
	// "original" for the sites' own file names
	Names string `json:"names"`
	// get all frames of animations, for joining them afterwards
	Animations bool `json:"animations"`
	// seconds to wait for a site that limits requests or is out of reach
	Patience int `json:"patience"`
	// the site, its login cookie, and if newer cookies can be asked for
	Site        string `json:"site"`
	LoginCookie string `json:"login_cookie"`
	CanRenew    bool   `json:"can_renew"`
}

// newCookies is sent to the engine while it runs, with the number of its
// question if it has asked.
type newCookies struct {
	ID      int      `json:"id,omitempty"`
	Cookies []cookie `json:"cookies"`
}

type event struct {
	Type        string          `json:"t"`
	ID          int             `json:"id"`
	N           int64           `json:"n"`
	Path        string          `json:"path"`
	URL         string          `json:"url"`
	Key         string          `json:"key"`
	Size        int64           `json:"size"`
	Linked      bool            `json:"linked"`
	Msg         string          `json:"msg"`
	Status      int             `json:"status"`
	Category    string          `json:"category"`
	Subcategory string          `json:"subcategory"`
	PostID      int             `json:"post_id"`
	Post        *post           `json:"post"`
	Data        json.RawMessage `json:"data"`
	// part of a Pixiv animation, which has a file per frame
	Animation *animation `json:"animation"`
	// of a converted file
	Ext string `json:"ext"`
	// that the site has replaced
	Cookies []cookie `json:"cookies"`
}

type animation struct {
	Frame  int             `json:"frame"`            // -1 if the file has all of them
	Frames json.RawMessage `json:"frames,omitempty"` // only with the first
}

// standby is an engine process that has loaded everything and waits for work.
type standby struct {
	cmd     *exec.Cmd
	sending sync.Mutex
	in      io.WriteCloser
	out     io.Reader
	stderr  *tail
}

func (e *engine) standby() (*standby, error) {
	cmd, err := e.cmd("media")
	if err != nil {
		return nil, err
	}
	detach(cmd)
	s := &standby{cmd: cmd, stderr: &tail{}}
	cmd.Stderr = s.stderr
	if s.in, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if s.out, err = cmd.StdoutPipe(); err != nil {
		return nil, err
	}
	return s, cmd.Start()
}

// send writes one line of JSON to the engine.
func (s *standby) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.sending.Lock()
	defer s.sending.Unlock()
	_, err = s.in.Write(append(b, '\n'))
	return err
}

// run hands over a job and reports events until the engine is done.
func (s *standby) run(ctx context.Context, job *mediaJob, report func(*event)) error {
	stop := context.AfterFunc(ctx, func() { s.cmd.Process.Kill() })
	defer stop()
	err := s.send(job)
	// from here on the engine stops when its input closes, however that happens
	finished := false
	if err == nil {
		r := bufio.NewReaderSize(s.out, 64<<10)
		for {
			line, err := r.ReadBytes('\n')
			var ev event
			if len(line) > 1 && json.Unmarshal(line, &ev) == nil {
				finished = finished || ev.Type == "done"
				report(&ev)
			}
			if err != nil {
				break
			}
		}
	}
	s.in.Close()
	err = s.cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !finished {
		if msg := s.stderr.last(); msg != "" {
			return fmt.Errorf("gallery-dl stopped: %s", msg)
		}
		return fmt.Errorf("gallery-dl stopped: %v", err)
	}
	return nil
}

func (s *standby) discard() {
	s.in.Close()
	s.cmd.Process.Kill()
	s.cmd.Wait()
}

// tail keeps the end of an output stream.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if len(t.buf) > 8192 {
		t.buf = t.buf[len(t.buf)-4096:]
	}
	return len(b), nil
}

func (t *tail) last() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := strings.Split(strings.TrimSpace(string(t.buf)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
