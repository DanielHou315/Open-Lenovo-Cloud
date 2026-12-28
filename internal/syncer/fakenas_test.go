package syncer

import (
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// fakeNAS reproduces the behaviour measured on a live device, quirks included.
type fakeNAS struct {
	wrongHash map[string]bool
	mu        sync.Mutex
	files     map[string]*node // absolute path -> node
	recycled  []string         // contents
	asked     []string         // the part of recycled that the client asked for
	uploads   map[string]*pending
	clock     int64
	nextID    int
	calls     map[string]int
	bytesIn   int
	maxChunk  int // largest upload request
	maxOpen   int // most uploads under way at once
	session   int

	dropRate float64                     // chance that a connection breaks
	rng      *rand.Rand                  //
	hook     func(kind, p string) string // may return "drop", "lose" (act, then drop), "hang", "empty"
}

type node struct {
	dir  bool
	data string
	time int64
}

type pending struct {
	dst     string
	size    int
	replace bool
	buf     []byte
	counted int
}

func newFakeNAS() *fakeNAS {
	return &fakeNAS{files: map[string]*node{"/": {dir: true}, "public": {dir: true}}, uploads: map[string]*pending{}, clock: 1700000000, calls: map[string]int{}}
}

func (n *fakeNAS) setHook(f func(kind, p string) string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hook = f
}

func (n *fakeNAS) swap(files map[string]*node) map[string]*node {
	n.mu.Lock()
	defer n.mu.Unlock()
	old := n.files
	n.files = files
	return old
}

func (n *fakeNAS) received() int { n.mu.Lock(); defer n.mu.Unlock(); return n.bytesIn }

func (n *fakeNAS) tick() int64 { n.clock++; return n.clock }

func (n *fakeNAS) free(p string) string {
	ext := path.Ext(p)
	q := p
	for i := 1; n.files[q] != nil; i++ {
		q = fmt.Sprintf("%s_%d%s", strings.TrimSuffix(p, ext), i, ext)
	}
	return q
}

func (n *fakeNAS) mkdirs(p string) {
	for ; p != "/" && p != "."; p = path.Dir(p) {
		if n.files[p] == nil {
			n.files[p] = &node{dir: true, time: n.clock}
		}
	}
}

func (n *fakeNAS) under(p string) []string {
	var out []string
	for q := range n.files {
		if q != p && strings.HasPrefix(q, strings.TrimSuffix(p, "/")+"/") {
			out = append(out, q)
		}
	}
	return out
}

func (n *fakeNAS) remove(p string) {
	for _, q := range append(n.under(p), p) {
		if f := n.files[q]; f != nil && !f.dir {
			n.recycled = append(n.recycled, f.data)
		}
		delete(n.files, q)
	}
}

func (n *fakeNAS) contents(p string) (out []string) {
	for _, q := range append(n.under(p), p) {
		if f := n.files[q]; f != nil && !f.dir {
			out = append(out, f.data)
		}
	}
	return out
}

func (n *fakeNAS) rename(from, to string) {
	for _, q := range append(n.under(from), from) {
		n.files[to+strings.TrimPrefix(q, from)] = n.files[q]
		delete(n.files, q)
	}
}

func (n *fakeNAS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	reply := func(data any) { _ = json.NewEncoder(w).Encode(map[string]any{"result": true, "data": data}) }
	fail := func(code int) {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": false, "error": map[string]any{"code": code, "msg": "x"}})
	}
	valid := fmt.Sprint("s", n.session)
	entry := func(p string) map[string]any {
		f := n.files[p]
		m := map[string]any{"name": path.Base(p), "type": "file", "size": len(f.data), "time": f.time, "path": p}
		if f.dir {
			m["path"] = strings.TrimSuffix(p, "/") + "/"
			files, dirs := 0, 0
			for _, q := range n.under(p) {
				if n.files[q].dir {
					dirs++
				} else {
					files++
				}
			}
			m["type"], m["size"], m["files"], m["dirs"] = "dir", 4096, files, dirs
		}
		return m
	}
	gate := func(kind, p string) (after func()) {
		n.calls[kind]++
		what := ""
		if n.hook != nil {
			what = n.hook(kind, p)
		}
		if n.dropRate > 0 && n.rng.Float64() < n.dropRate {
			what = [...]string{"drop", "lose"}[n.rng.Intn(2)]
		}
		switch what {
		case "drop":
			panic(http.ErrAbortHandler)
		case "hang": // a dead link: no answer, no error
			n.mu.Unlock()
			<-r.Context().Done()
			n.mu.Lock()
			panic(http.ErrAbortHandler)
		case "lose":
			return func() { panic(http.ErrAbortHandler) }
		}
		return func() {}
	}

	switch r.URL.Path {
	case "/oneapi/v1/file/upload":
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			return
		}
		if r.FormValue("session") != valid {
			fail(-40001)
			return
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			fail(-1)
			return
		}
		b, _ := io.ReadAll(f)
		dst := path.Join(r.FormValue("todir"), r.FormValue("name"))
		after := gate("upload", dst)
		n.bytesIn += len(b)
		n.maxChunk = max(n.maxChunk, len(b))
		id, off := r.FormValue("pid"), 0
		if id == "" {
			n.nextID++
			id = fmt.Sprint("pid", n.nextID)
			size, _ := strconv.Atoi(r.FormValue("size"))
			n.uploads[id] = &pending{dst: dst, size: size, replace: r.FormValue("overwrite") == "1"}
			n.maxOpen = max(n.maxOpen, len(n.uploads))
		} else {
			off, _ = strconv.Atoi(r.FormValue("offset"))
		}
		u := n.uploads[id]
		if u == nil {
			after()
			w.WriteHeader(400)
			fail(-42010)
			return
		}
		if off > len(u.buf) {
			w.WriteHeader(400)
			fail(-42012)
			return
		}
		if off == 0 && u.counted > 0 {
			u.counted += len(b) // the device counts a repeated first chunk twice
		} else {
			u.buf = append(u.buf[:off], b...)
			u.counted = max(u.counted, len(u.buf))
		}
		if u.counted >= u.size {
			delete(n.uploads, id)
			n.mkdirs(path.Dir(u.dst))
			d := u.dst
			if !u.replace {
				d = n.free(d)
			}
			n.files[d] = &node{data: string(u.buf), time: n.tick()}
		}
		after()
		reply(map[string]any{"pid": id, "size": u.size, "len": u.counted})
	case "/oneapi/file/download":
		p := r.URL.Query().Get("path")
		after := gate("download", p)
		if r.URL.Query().Get("session") != valid {
			w.WriteHeader(400)
			fail(-40001)
			return
		}
		f := n.files[p]
		if f == nil || f.dir {
			http.NotFound(w, r)
			return
		}
		if n.dropRate > 0 && len(f.data) > 1 && n.rng.Float64() < n.dropRate {
			w.Header().Set("Content-Length", fmt.Sprint(len(f.data))) // breaks halfway
			if r.Header.Get("Range") == "" {
				_, _ = io.WriteString(w, f.data[:len(f.data)/2])
				w.(http.Flusher).Flush()
			}
			panic(http.ErrAbortHandler)
		}
		after()
		http.ServeContent(w, r, "", time.Unix(f.time, 0), strings.NewReader(f.data))
	default:
		var q struct {
			Method, Session string
			Params          struct {
				Cmd, Newname, Todir string
				Path                any
				Page, Num           int
			}
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		if q.Method == "access" {
			gate("access", "")()
			reply(map[string]any{"session": valid})
			return
		}
		if q.Session != valid {
			fail(-40001)
			return
		}
		p, _ := q.Params.Path.(string)
		paths := []string{path.Clean(p)}
		if l, ok := q.Params.Path.([]any); ok {
			p, paths = l[0].(string), nil
			for _, v := range l {
				paths = append(paths, path.Clean(v.(string)))
			}
		}
		if p == "public" && q.Params.Cmd == "attributes" { // needs the slash, unlike other folders
			fail(-40004)
			return
		}
		p = path.Clean(p)
		after := gate(q.Method+q.Params.Cmd, p)
		if q.Method == "list" {
			n.calls["list request"]++
			var all []any
			for i, d := range paths {
				if i > 0 {
					defer gate("list", d)()
				}
				if n.hook != nil && n.hook("list", d) == "empty" {
					continue
				}
				for _, f := range n.under(d) {
					if path.Dir(f) == d {
						all = append(all, entry(f))
					}
				}
			}
			after()
			reply(map[string]any{"total": len(all), "pages": 1, "files": all}) // also for missing folders
			return
		}
		if q.Method == "listdb" { // the index of the public space; ids grow like times
			total, newest := 0, int64(0)
			for _, f := range n.under("public") {
				if !n.files[f].dir {
					total++
					newest = max(newest, n.files[f].time)
				}
			}
			after()
			reply(map[string]any{"total": total, "files": []any{map[string]any{"id": newest}}})
			return
		}
		if q.Params.Cmd == "mkdir" {
			n.mkdirs(p)
			after()
			reply(nil)
			return
		}
		if n.files[p] == nil {
			after()
			fail(-40004)
			return
		}
		if q.Method == "info" {
			after()
			f := n.files[p]
			sum := sha1.Sum([]byte(f.data))
			if n.wrongHash[p] { // the NAS keeps checksums that do not fit some intact files
				sum = sha1.Sum([]byte("stale"))
			}
			reply([]any{map[string]any{"hash": fmt.Sprintf("v1-%x", sum), "size": len(f.data)}})
			return
		}
		switch q.Params.Cmd {
		case "attributes":
			after()
			reply(entry(p))
			return
		case "rename":
			d := path.Join(path.Dir(p), q.Params.Newname)
			if n.files[d] != nil {
				fail(-40005)
				return
			}
			n.rename(p, d)
		case "move":
			n.mkdirs(q.Params.Todir)
			n.rename(p, n.free(path.Join(q.Params.Todir, path.Base(p))))
		case "delete":
			n.asked = append(n.asked, n.contents(p)...)
			n.remove(p)
		}
		after()
		reply(nil)
	}
}
