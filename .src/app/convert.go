package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// original is a downloaded file that a lossless one took the place of. The
// store keeps it for as long as a save has the lossless one.
type original struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// converted is what the store knows about a lossless file.
type converted struct {
	SHA256    string   `json:"sha256"`
	Ext       string   `json:"ext"`
	Originals []string `json:"originals"`
}

// conversion counts what became of a save's media.
type conversion struct {
	files        int // downloaded ones
	before, now  int64
	kept, failed map[string]int // reason: files
}

// toConvert is a file, or all frames of an animation.
type toConvert struct {
	ID     int             `json:"id"`
	Srcs   []string        `json:"srcs"`
	Out    string          `json:"out"`
	Frames json.RawMessage `json:"frames,omitempty"`

	files []int // indexes of paths
	key   string
}

var (
	reFrame = regexp.MustCompile(`_?ugoira\d*$`)
	// what the converter looks into. Everything else has nothing to gain.
	reLossy = regexp.MustCompile(`(?i)\.(jpe?g|jpe|jfif|webp|avif|hei[cf]|jxl|mp4|m4v|webm|mov|mkv|avi|flv|f4v|mpe?g|ts|m2ts|wmv|asf|3gp|mp3|m4[ab]|aac|og[ga]|opus|wma)$`)
)

// lossless puts a lossless file in the place of every lossy one. Nothing is
// lost if it fails or is stopped: the downloaded file then stays. It returns
// the remaining files.
func (a *app) lossless(ctx context.Context, dir, mode string, st *store, m *media, paths []string, infos []fileInfo) ([]string, []fileInfo) {
	if mode == "off" {
		return paths, infos
	}
	var list []*toConvert
	animations := map[int][]int{} // files by post
	taken := map[string]bool{}
	for i, p := range paths {
		taken[strings.ToLower(p)] = true
		if infos[i].SHA256 == "" {
			continue
		}
		if ev := m.files[p]; ev != nil && ev.Animation != nil {
			animations[ev.PostID] = append(animations[ev.PostID], i)
		} else if reLossy.MatchString(p) {
			list = append(list, &toConvert{files: []int{i}})
		}
	}
	for _, files := range animations {
		frame := func(i int) int { return m.files[paths[files[i]]].Animation.Frame }
		sort.Slice(files, func(i, j int) bool { return frame(i) < frame(j) })
		var frames []json.RawMessage
		first := m.files[paths[files[0]]].Animation
		if json.Unmarshal(first.Frames, &frames) == nil && (first.Frame < 0 && len(files) == 1 || len(files) == len(frames)) {
			list = append(list, &toConvert{files: files, Frames: first.Frames})
		}
	}
	if len(list) == 0 {
		return paths, infos
	}

	tmp, err := os.MkdirTemp(dir, ".convert-*")
	if err != nil {
		a.ui.warn("could not convert anything: %v", err)
		return paths, infos
	}
	defer os.RemoveAll(tmp)
	gone := map[int]bool{}
	c := &m.converted
	c.kept, c.failed = map[string]int{}, map[string]int{}

	// replace puts file, which is in the store, in the place of an item's files
	replace := func(t *toConvert, conv *converted, size int64, put func(dest string) error) {
		i := t.files[0]
		old := paths[i]
		ext := filepath.Ext(old)
		stem := strings.TrimSuffix(old, ext)
		if t.Frames != nil {
			if s := reFrame.ReplaceAllString(stem, ""); filepath.Base(s) != "" && filepath.Dir(s) == filepath.Dir(old) {
				stem = s
			}
		}
		dest := stem + conv.Ext
		if dest == old { // .mkv to .mkv: make room, it goes to the store below
			aside := filepath.Join(tmp, "old-"+filepath.Base(old))
			if os.Rename(old, aside) != nil {
				c.failed["could not be written"] += len(t.files)
				return
			}
			defer func() {
				if fileSize(old) < 0 {
					os.Rename(aside, old)
				}
			}()
			old = aside
		}
		for n := 1; dest != paths[i] && taken[strings.ToLower(dest)]; n++ {
			if dest = stem + ext + conv.Ext; n > 1 {
				dest = stem + ext + "." + strconv.Itoa(n) + conv.Ext
			}
		}
		if put(dest) != nil {
			c.failed["could not be written"] += len(t.files)
			return
		}
		taken[strings.ToLower(dest)] = true
		info := fileInfo{Path: relSlash(dir, dest), Size: size, SHA256: conv.SHA256, URL: infos[i].URL}
		var ev *event
		for n, j := range t.files {
			p := paths[j]
			info.Originals = append(info.Originals, original{filepath.Base(p), infos[j].Size, infos[j].SHA256})
			c.files++
			c.before += infos[j].Size
			if e := m.files[p]; e != nil {
				if ev == nil {
					first := *e
					ev = &first
				} else {
					ev.Size += e.Size
				}
				delete(m.files, p)
			}
			for _, side := range []string{".json", ".txt"} {
				if f := metaPath(dir, p) + side; n == 0 {
					os.Rename(f, metaPath(dir, dest)+side)
				} else {
					os.Remove(f) // the same but for the frame's number
				}
			}
			if n == 0 {
				p = old
			}
			st.keep(p, infos[j].SHA256)
			if n > 0 {
				gone[j] = true
			}
		}
		c.now += size
		a.ui.log("convert", "%s is now %s, %s", info.Originals[0].Name, filepath.Base(dest), formatBytes(size))
		if ev != nil {
			ev.Path = dest
			m.files[dest] = ev
		}
		paths[i], infos[i] = dest, info
	}

	// what was converted for an earlier save is done already
	var todo []*toConvert
	byID := map[int]*toConvert{}
	for _, t := range list {
		key := []string{mode}
		for _, i := range t.files {
			key = append(key, infos[i].SHA256)
			t.Srcs = append(t.Srcs, paths[i])
		}
		t.key = strings.Join(append(key, string(t.Frames)), "\n")
		if conv := st.converted(t.key); conv != nil {
			if size := fileSize(st.object(conv.SHA256)); size >= 0 {
				before := c.files
				replace(t, conv, size, func(dest string) error { return os.Link(st.object(conv.SHA256), dest) })
				if c.files > before {
					continue
				}
				delete(c.failed, "could not be written")
			}
		}
		t.ID = len(todo) + 1
		t.Out = filepath.Join(tmp, strconv.Itoa(t.ID))
		todo = append(todo, t)
		byID[t.ID] = t
	}

	if len(todo) > 0 {
		var done atomic.Int64
		stop := a.ui.watch(func() string {
			return fmt.Sprintf("  lossless copies: %d of %d", done.Load(), len(todo))
		})
		var err error
		if ctx.Err() == nil {
			err = a.eng.convert(ctx, mode, todo, func(ev *event) {
				t := byID[ev.ID]
				if t == nil {
					return
				}
				name := filepath.Base(t.Srcs[0])
				if ev.Type == "start" {
					a.ui.log("convert", "converting %s, %s", name, formatBytes(fileSize(t.Srcs[0])))
					return
				}
				done.Add(1)
				if ev.Type == "kept" {
					a.ui.log("convert", "keeping %s as it is: %s", name, firstSet(ev.Msg, "nothing to gain"))
					if ev.Msg != "" {
						c.kept[ev.Msg] += len(t.files)
					}
					return
				}
				file := t.Out + ev.Ext
				sha, size, _, err := st.ingest(file)
				if err != nil {
					c.failed["could not be written"] += len(t.files)
					return
				}
				conv := &converted{SHA256: sha, Ext: ev.Ext}
				for _, i := range t.files {
					conv.Originals = append(conv.Originals, infos[i].SHA256)
				}
				replace(t, conv, size, func(dest string) error { return os.Rename(file, dest) })
				st.setConverted(t.key, conv)
			})
		}
		stop()
		if ctx.Err() != nil {
			c.failed["stopped before they were converted"] += len(todo) - int(done.Load())
		}
		if err != nil && ctx.Err() == nil {
			a.ui.warn("not everything could be converted: %v", err)
		}
	}

	var p2 []string
	var i2 []fileInfo
	for i := range paths {
		if !gone[i] {
			p2, i2 = append(p2, paths[i]), append(i2, infos[i])
		}
	}
	return p2, i2
}

// metaPath is where the metadata of a media file is, without its extension.
func metaPath(dir, file string) string {
	rel, err := filepath.Rel(filepath.Join(dir, mediaDir), file)
	if err != nil {
		rel = filepath.Base(file)
	}
	return filepath.Join(dir, metaDir, rel)
}

func relSlash(dir, file string) string {
	rel, _ := filepath.Rel(dir, file)
	return filepath.ToSlash(rel)
}

// String describes the result for the report.
func (c *conversion) String() string {
	var parts []string
	if c.files > 0 {
		parts = append(parts, fmt.Sprintf("%s converted, %s became %s", plural(c.files, "file"), formatBytes(c.before), formatBytes(c.now)))
	}
	for _, list := range []map[string]int{c.kept, c.failed} {
		var reasons []string
		for reason := range list {
			reasons = append(reasons, reason)
		}
		sort.Strings(reasons)
		for _, reason := range reasons {
			if list[reason] == 0 {
				continue
			}
			parts = append(parts, fmt.Sprintf("%d kept as downloaded (%s)", list[reason], shorten(printable(reason), 80)))
		}
	}
	return strings.Join(parts, ", ")
}

// convert runs the converter and reports every finished item.
func (e *engine) convert(ctx context.Context, mode string, list []*toConvert, each func(*event)) error {
	cmd, err := e.cmd("convert")
	if err != nil {
		return err
	}
	detach(cmd)
	var stderr tail
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	// it stops, with its helpers, as soon as its input is closed
	stop := context.AfterFunc(ctx, func() {
		in.Close()
		time.AfterFunc(5*time.Second, func() { cmd.Process.Kill() })
	})
	defer stop()
	job, _ := json.Marshal(map[string]any{"mode": mode, "files": list})
	go in.Write(append(job, '\n'))

	n := 0
	lines := bufio.NewScanner(out)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		ev := &event{}
		if json.Unmarshal(lines.Bytes(), ev) != nil {
			continue
		}
		switch ev.Type {
		case "converted", "kept":
			n++
			each(ev)
		case "start":
			each(ev)
		}
	}
	err = cmd.Wait()
	in.Close()
	if n < len(list) && ctx.Err() == nil {
		return fmt.Errorf("the converter stopped: %v %s", err, stderr.last())
	}
	return ctx.Err()
}

func (s *store) converted(key string) *converted {
	var c converted
	if readJSON(s.record("lossless", key), &c) != nil || len(c.SHA256) != 64 || !strings.HasPrefix(c.Ext, ".") {
		return nil
	}
	return &c
}

func (s *store) setConverted(key string, c *converted) {
	writeJSON(s.record("lossless", key), c, 0o644)
}

// keep takes a downloaded file out of a save and makes sure the store has it.
func (s *store) keep(path, sha string) {
	obj := s.object(sha)
	if fileSize(obj) < 0 { // no hard links here
		if os.MkdirAll(filepath.Dir(obj), 0o755) == nil {
			os.Rename(path, obj)
		}
		return
	}
	if runtime.GOOS == "windows" {
		os.Chmod(path, 0o644)
	}
	os.Remove(path)
}

// originals lists the downloaded files whose lossless ones are still used.
func (s *store) originals() map[string]bool {
	keep := map[string]bool{}
	files, _ := filepath.Glob(filepath.Join(globEscape(s.dir), "lossless", "*", "*"))
	for _, f := range files {
		var c converted
		if readJSON(f, &c) != nil || len(c.SHA256) != 64 {
			continue
		}
		obj := s.object(c.SHA256)
		// without hard links, nobody can tell whether it is used
		if fi, err := os.Stat(obj); err != nil || linkCount(obj, fi) > 1 {
			for _, sha := range c.Originals {
				keep[sha] = true
			}
		}
	}
	return keep
}
