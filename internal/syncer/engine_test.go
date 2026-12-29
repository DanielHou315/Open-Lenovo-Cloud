package syncer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DanielHou315/open-lenovo-cloud/internal/oneapi"
)

type rig struct {
	t    *testing.T
	nas  *fakeNAS
	e    *Engine
	root string
	cfg  Config
	tick int64
}

func newRig(t *testing.T, tweak ...func(*Config)) *rig {
	t.Helper()
	n := newFakeNAS()
	srv := httptest.NewUnstartedServer(n)
	srv.Config.ErrorLog = nil
	srv.Start()
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	dir := t.TempDir()
	r := &rig{t: t, nas: n, root: filepath.Join(dir, "sync"), tick: time.Now().Add(-time.Hour).UnixNano()}
	if err := os.Mkdir(r.root, 0o755); err != nil {
		t.Fatal(err)
	}
	r.cfg = Config{Root: r.root, DBFile: filepath.Join(dir, "db"), Settle: time.Nanosecond, MinFree: 1, Backoff: time.Nanosecond,
		MinChunk: 16, ChunkTarget: time.Nanosecond, // chunks stay at 16 bytes
		API: &oneapi.Client{Base: srv.URL, HTTP: &http.Client{Timeout: 10 * time.Second},
			Token: func(context.Context, bool) (string, error) { return "tok", nil }}}
	for _, f := range tweak {
		f(&r.cfg)
	}
	r.open()
	t.Cleanup(func() { r.e.Close() })
	return r
}

func (r *rig) open() {
	r.t.Helper()
	e, err := New(r.cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	e.chunk = 16 // bytes: makes every transfer a multi-chunk one
	r.e = e
}

func (r *rig) restart() { r.e.Close(); r.open() }

func (r *rig) write(rel, data string) {
	r.t.Helper()
	p := filepath.Join(r.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		r.t.Fatal(err)
	}
	r.tick += int64(time.Millisecond)
	if err := os.Chtimes(p, time.Unix(0, r.tick), time.Unix(0, r.tick)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) rwrite(rel, data string) {
	r.nas.mu.Lock()
	defer r.nas.mu.Unlock()
	r.nas.mkdirs(path.Dir(r.rpath(rel)))
	r.nas.files[r.rpath(rel)] = &node{data: data, time: r.nas.tick()}
}

func (r *rig) rremove(rel string) {
	r.nas.mu.Lock()
	defer r.nas.mu.Unlock()
	r.nas.remove(r.rpath(rel))
}

func (r *rig) rpath(rel string) string { return r.e.rpath(rel) }

func (r *rig) cycle() Result {
	r.t.Helper()
	res, err := r.e.Cycle(context.Background())
	if err != nil {
		r.t.Fatalf("cycle: %v", err)
	}
	return res
}

func (r *rig) settle() {
	r.t.Helper()
	for range 20 {
		if res := r.cycle(); res.Done == 0 && res.Waiting == 0 {
			return
		}
	}
	r.t.Fatal("never settles")
}

// trees returns path -> contents ("<dir>" for folders) for both sides.
func (r *rig) trees() (local, remote map[string]string) {
	local, remote = map[string]string{}, map[string]string{}
	_ = filepath.WalkDir(r.root, func(p string, d fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(r.root, p)
		if rel == "." {
			return nil
		}
		if ignored(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			local[rel] = "<dir>"
		} else {
			b, _ := os.ReadFile(p)
			local[rel] = string(b)
		}
		return nil
	})
	r.nas.mu.Lock()
	defer r.nas.mu.Unlock()
	for p, f := range r.nas.files {
		rel, inside := strings.CutPrefix(p, strings.TrimSuffix(r.rpath(""), "/")+"/")
		if inside && rel != "" && !ignored(rel) {
			remote[rel] = f.data
			if f.dir {
				remote[rel] = "<dir>"
			}
		}
	}
	return
}

func (r *rig) want(files map[string]string) {
	r.t.Helper()
	l, m := r.trees()
	if !reflect.DeepEqual(l, m) {
		r.t.Fatalf("sides differ\nlocal: %q\nNAS:   %q", l, m)
	}
	if files != nil && !reflect.DeepEqual(l, files) {
		r.t.Fatalf("got  %q\nwant %q", l, files)
	}
}

// wantKept checks that both sides match, apart from what is marked as kept.
func (r *rig) wantKept() {
	r.t.Helper()
	l, m := r.trees()
	base, err := r.e.st.load()
	if err != nil {
		r.t.Fatal(err)
	}
	for p := range m {
		if _, here := l[p]; !here && base[p].Kept {
			delete(m, p)
		} else if base[p].Kept {
			r.t.Fatalf("%s is here, but marked as kept", p)
		}
	}
	if !reflect.DeepEqual(l, m) {
		r.t.Fatalf("sides differ\nlocal: %q\nNAS:   %q", l, m)
	}
}

func (r *rig) trashed() []string {
	var out []string
	_ = filepath.WalkDir(filepath.Join(r.root, trashDir), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			out = append(out, string(b))
		}
		return nil
	})
	return out
}

func TestBothDirections(t *testing.T) {
	r := newRig(t)
	long := strings.Repeat("0123456789", 20)
	r.write("a/long.bin", long)
	r.write("empty", "")
	r.rwrite("b/中文 & #1.txt", long+"!")
	r.settle()
	r.want(map[string]string{"a": "<dir>", "a/long.bin": long, "empty": "", "b": "<dir>", "b/中文 & #1.txt": long + "!"})

	r.write("b/中文 & #1.txt", "edited here")
	r.rwrite("a/long.bin", "edited there")
	r.settle()
	r.want(map[string]string{"a": "<dir>", "a/long.bin": "edited there", "empty": "", "b": "<dir>", "b/中文 & #1.txt": "edited here"})
	if got := r.trashed(); len(got) != 1 || got[0] != long {
		t.Fatalf("replaced local version not kept: %q", got)
	}
	// Quiet runs transfer nothing.
	up, down := r.nas.calls["upload"], r.nas.calls["download"]
	r.cycle()
	if r.nas.calls["upload"] != up || r.nas.calls["download"] != down+1 { // +1: the marker
		t.Fatal("an idle cycle transferred files")
	}
}

func TestDeletes(t *testing.T) {
	r := newRig(t)
	for i := range 12 {
		r.write(fmt.Sprintf("keep/%d", i), fmt.Sprint("k", i))
	}
	r.write("d/x/1", "one")
	r.write("d/2", "two")
	r.write("e/3", "three")
	r.settle()
	os.RemoveAll(filepath.Join(r.root, "d"))
	r.rremove("e")
	r.settle()
	r.want(nil)
	l, _ := r.trees()
	if len(l) != 13 {
		t.Fatalf("left: %q", l)
	}
	sort.Strings(r.nas.recycled)
	if !reflect.DeepEqual(r.nas.recycled, []string{"one", "three", "two"}) || r.nas.calls["managedelete"] != 1 {
		t.Fatalf("NAS recycle bin: %q after %d calls", r.nas.recycled, r.nas.calls["managedelete"])
	}
	if got := r.trashed(); len(got) != 0 { // the recycle bin on the NAS has it
		t.Fatalf("local trash: %q", got)
	}
}

func TestRunEndsOnTime(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Slice, c.Transfers = time.Nanosecond, 1 })
	for i := range 30 {
		r.rwrite(fmt.Sprint("small/", i), "x")
	}
	res := r.cycle()
	if res.Paused == 0 || res.Done > 10 {
		t.Fatalf("one run did everything: %+v", res)
	}
	if p := r.e.Progress(); p.Phase != "done" || p.Planned < 30 || p.Done == 0 || p.Listed == 0 {
		t.Fatalf("progress: %+v", p)
	}
	for range 60 {
		if res := r.cycle(); res.Done == 0 && res.Waiting == 0 {
			r.want(nil)
			return
		}
	}
	t.Fatal("never finishes")
}

func TestLargeUploadsGoOneAtATimeInSmallRequests(t *testing.T) {
	r := newRig(t, func(c *Config) { c.MinChunk, c.ChunkTarget = 256<<10, time.Hour }) // chunks would grow
	for i := range 3 {
		r.write(fmt.Sprint("big", i), strings.Repeat(fmt.Sprint(i), 3<<20))
	}
	r.settle()
	r.want(nil)
	if r.nas.maxChunk > maxChunk || r.nas.maxOpen != 1 {
		t.Fatalf("largest request %d bytes, %d uploads at once", r.nas.maxChunk, r.nas.maxOpen)
	}
}

func TestKeep(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Keep = true })
	for _, f := range []string{"tv/show/1", "tv/show/2", "film", "stay"} {
		r.rwrite(f, f)
	}
	r.settle()
	os.RemoveAll(filepath.Join(r.root, "tv"))
	os.Remove(filepath.Join(r.root, "film"))
	r.settle() // even though most files went: nothing is deleted, so nothing needs approval
	r.restart()
	r.settle()
	l, m := r.trees()
	if len(l) != 1 || len(m) != 6 || len(r.nas.recycled) != 0 {
		t.Fatalf("local %q\nNAS %q", l, m)
	}

	// New and edited files on the NAS still arrive; the kept ones next to them do not.
	r.rwrite("tv/show/3", "3")
	r.rwrite("film", "film, better")
	r.settle()
	if l, _ = r.trees(); l["tv/show/3"] != "3" || l["film"] != "film, better" || l["tv/show/1"] != "" {
		t.Fatalf("local %q", l)
	}

	// Going back to two-way must not catch up on the deletions.
	r.e.cfg.Keep = false
	r.settle()
	os.RemoveAll(filepath.Join(r.root, "tv"))
	r.settle()
	l, m = r.trees()
	if m["tv/show/1"] == "" || m["tv/show/3"] != "" || l["tv"] != "" {
		t.Fatalf("local %q\nNAS %q", l, m)
	}

	// Asking for them brings them back.
	if n, err := Fetch(r.cfg.DBFile, "tv/show"); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	r.settle()
	r.settle()
	r.want(nil)
	if l, _ = r.trees(); l["tv/show/1"] == "" {
		t.Fatalf("local %q", l)
	}
}

func TestKeepStillRenames(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Keep = true })
	r.write("old/a", "a")
	r.write("old/sub/b", "b")
	r.settle()
	sent := r.nas.received()
	os.Rename(filepath.Join(r.root, "old"), filepath.Join(r.root, "new"))
	r.settle()
	r.want(map[string]string{"new": "<dir>", "new/a": "a", "new/sub": "<dir>", "new/sub/b": "b"})
	if r.nas.received() != sent {
		t.Fatal("sent again")
	}
}

func TestKeptFilePutBack(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Keep = true })
	for _, f := range []string{"same", "edited", "deleted there"} {
		r.write(f, f)
	}
	r.settle()
	aside := t.TempDir()
	for _, f := range []string{"same", "edited", "deleted there"} {
		os.Rename(filepath.Join(r.root, f), filepath.Join(aside, f))
	}
	r.settle()
	r.rremove("deleted there")
	for _, f := range []string{"same", "deleted there"} {
		os.Rename(filepath.Join(aside, f), filepath.Join(r.root, f))
	}
	r.write("edited", "new text")
	r.settle()
	r.settle()
	r.wantKept()
	r.want(map[string]string{"same": "same", "edited": "new text", "deleted there": "deleted there"})
}

func TestManyDeletionsWait(t *testing.T) {
	base, remote, local := map[string]Base{}, map[string]Remote{}, map[string]Local{}
	for i := range 3000 {
		p := fmt.Sprint(i)
		base[p], remote[p] = Base{Size: 1, Hash: p, RemoteTime: 1}, Remote{Size: 1, Time: 1}
		if i >= manyFiles {
			local[p] = Local{Size: 1, Hash: p}
		}
	}
	if files, id := MassDeletion(Plan(local, remote, base, false), base); id == "" || len(files) != manyFiles {
		t.Fatal("not held back")
	}
	if _, id := MassDeletion(Plan(local, remote, base, true), base); id != "" {
		t.Fatal("held back although nothing would be deleted")
	}
	local["0"] = Local{Size: 1, Hash: "0"}
	if _, id := MassDeletion(Plan(local, remote, base, false), base); id != "" {
		t.Fatal("held back too early")
	}
}

func TestInterruptedDeletionKeepsItsApproval(t *testing.T) {
	r := newRig(t)
	for i := range 20 {
		r.write(fmt.Sprint(i), fmt.Sprint("v", i))
	}
	r.settle()
	for i := range 19 {
		os.Remove(filepath.Join(r.root, fmt.Sprint(i)))
	}
	id := r.cycle().DeleteID
	if err := Approve(r.cfg.DBFile, id); id == "" || err != nil {
		t.Fatal(id, err)
	}
	n := 0
	r.nas.setHook(func(kind, _ string) string {
		if kind == "managedelete" {
			if n++; n > 3 {
				return "drop"
			}
		}
		return ""
	})
	_, _ = r.e.Cycle(context.Background())
	r.nas.setHook(nil)
	if res := r.cycle(); res.DeleteID != "" {
		t.Fatal("asks again for the rest")
	}
	r.settle()
	r.want(map[string]string{"19": "v19"})
}

func TestOldDatabaseIsUpgraded(t *testing.T) {
	r := newRig(t)
	r.write("a", "a")
	r.settle()
	if _, err := r.e.st.db.Exec(`ALTER TABLE base DROP COLUMN kept`); err != nil {
		t.Fatal(err)
	}
	r.restart()
	r.settle()
	r.want(map[string]string{"a": "a"})
}

func TestLeftoverMarkerIsHarmless(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Remote = "public" })
	r.rwrite("films/"+markerName, "from when only films was synced")
	r.rwrite("films/a", "a")
	r.settle()
	r.settle()
	r.want(map[string]string{"films": "<dir>", "films/a": "a"})
}

func TestMistypedSpaceIsNotCreated(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Remote = "public/flims" })
	if _, err := r.e.Cycle(context.Background()); !errors.Is(err, ErrMarker) {
		t.Fatal(err)
	}
	if r.nas.files["public/flims"] != nil {
		t.Fatal("created")
	}
}

func TestTrashTakesFileAndFolderOfSameName(t *testing.T) {
	r := newRig(t)
	r.write("d/e", "file")
	r.settle()
	r.rwrite("d/e", "file, new version")
	r.settle()
	r.rremove("d/e")
	r.settle()
	r.write("d/e/c", "in a folder")
	r.settle()
	r.rwrite("d/e/c", "in a folder, new version")
	r.settle()
	if got := r.trashed(); len(got) != 2 {
		t.Fatalf("trash: %q", got)
	}
}

func TestEditBeatsDelete(t *testing.T) {
	r := newRig(t)
	r.write("d/a", "a1")
	r.write("d/b", "b1")
	r.write("c", "c")
	r.settle()
	os.RemoveAll(filepath.Join(r.root, "d")) // deleted here, one file edited there
	r.rwrite("d/a", "a2")
	r.settle()
	r.want(map[string]string{"c": "c", "d": "<dir>", "d/a": "a2"})
	r.rremove("d") // deleted there, edited here
	r.write("d/a", "a3")
	r.settle()
	r.want(map[string]string{"c": "c", "d": "<dir>", "d/a": "a3"})
}

func TestConflictKeepsBoth(t *testing.T) {
	r := newRig(t)
	r.write("doc.txt", "base")
	r.write("same.txt", "base")
	r.settle()
	r.write("doc.txt", "mine")
	r.rwrite("doc.txt", "theirs")
	r.write("same.txt", "both made this edit")
	r.rwrite("same.txt", "both made this edit")
	res := r.cycle()
	if len(res.Conflicts) != 1 {
		t.Fatalf("conflicts: %q", res.Conflicts)
	}
	r.settle()
	r.want(map[string]string{"doc.txt": "theirs", res.Conflicts[0]: "mine", "same.txt": "both made this edit"})
	// A file on one side and a folder of that name on the other.
	r.write("x", "file here")
	r.rwrite("x/inside", "folder there")
	r.settle()
	l, _ := r.trees()
	if l["x/inside"] != "folder there" || len(l) != 6 {
		t.Fatalf("got %q", l)
	}
	r.want(nil)
}

func TestRenameMovesOnNAS(t *testing.T) {
	r := newRig(t)
	for i := range 6 {
		r.write(fmt.Sprintf("old/%d.bin", i), strings.Repeat(fmt.Sprint(i), 100))
	}
	r.settle()
	in := r.nas.received()
	if err := os.Rename(filepath.Join(r.root, "old"), filepath.Join(r.root, "new")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(r.root, "new/0.bin"), filepath.Join(r.root, "new/zero.bin")); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.want(nil)
	if n := r.nas.received() - in; n != 0 {
		t.Fatalf("a rename uploaded %d bytes", n)
	}
	if l, _ := r.trees(); l["new/zero.bin"] == "" || l["old"] != "" {
		t.Fatalf("got %q", l)
	}
}

func TestMassDeletionWaitsForApproval(t *testing.T) {
	r := newRig(t)
	for i := range 6 {
		r.write(fmt.Sprintf("d/%d", i), fmt.Sprint(i))
	}
	r.settle()
	r.rremove("d") // e.g. the NAS lost a disk
	r.write("new", "still syncs")
	res := r.cycle()
	if len(res.Deletions) != 6 || res.DeleteID == "" {
		t.Fatalf("not held back: %+v", res)
	}
	l, m := r.trees()
	if len(l) != 8 || m["new"] != "still syncs" {
		t.Fatalf("local %q NAS %q", l, m)
	}
	if err := Approve(r.cfg.DBFile, "something else"); err != nil {
		t.Fatal(err)
	}
	if res = r.cycle(); res.DeleteID == "" {
		t.Fatal("a wrong ID was accepted")
	}
	if err := Approve(r.cfg.DBFile, res.DeleteID); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.want(map[string]string{"new": "still syncs"})
}

func TestMarkersStopSync(t *testing.T) {
	r := newRig(t)
	r.write("a", "a")
	r.settle()
	stopped := func(why string) {
		t.Helper()
		if _, err := r.e.Cycle(context.Background()); !errors.Is(err, ErrMarker) {
			t.Fatalf("%s: err = %v", why, err)
		}
	}
	// Local disk not mounted: the folder is there, but empty.
	os.Rename(r.root, r.root+".away")
	os.Mkdir(r.root, 0o755)
	stopped("empty mount point")
	os.Remove(r.root)
	stopped("no folder")
	os.Rename(r.root+".away", r.root)
	r.settle()
	// Another account, or an empty NAS.
	files := r.nas.swap(map[string]*node{"/": {dir: true}})
	stopped("empty NAS")
	r.nas.swap(files)
	r.settle()
	r.want(map[string]string{"a": "a"})
}

func TestScanErrorsAreNotDeletions(t *testing.T) {
	r := newRig(t)
	r.write("d/a", "a")
	r.write("b", "b")
	r.settle()
	r.nas.setHook(func(kind, p string) string {
		if kind == "list" && p == "/d" {
			return "drop"
		}
		return ""
	})
	if _, err := r.e.Cycle(context.Background()); err == nil {
		t.Fatal("a failed listing went unnoticed")
	}
	r.nas.setHook(nil)
	r.want(map[string]string{"d": "<dir>", "d/a": "a", "b": "b"})

	if os.Getuid() != 0 {
		os.Chmod(filepath.Join(r.root, "d"), 0)
		_, err := r.e.Cycle(context.Background())
		os.Chmod(filepath.Join(r.root, "d"), 0o755)
		if err == nil {
			t.Fatal("an unreadable local folder went unnoticed")
		}
		r.want(map[string]string{"d": "<dir>", "d/a": "a", "b": "b"})
	}
}

func TestDeadLinkIsNoticed(t *testing.T) {
	for _, c := range []struct{ kind, path string }{
		{"download", "/" + markerName}, {"list", "/"}, {"manageattributes", "/empty"}, {"download", "/there"}, {"info", "/big"},
		{"upload", "/here"}, {"managemkdir", "/dir"}, {"managedelete", "/gone"}, {"access", ""},
	} {
		t.Run(c.kind+c.path, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, func(c *Config) {
				c.IdleTimeout, c.ChunkTimeout = 200*time.Millisecond, 200*time.Millisecond
				c.API.Timeout, c.API.HTTP = 200*time.Millisecond, &http.Client{}
			})
			for _, f := range []string{"gone", "1", "2", "3"} {
				r.write(f, f)
			}
			r.settle()
			r.write("here", "x")
			r.write("dir/x", "y")
			r.rwrite("there", "z")
			r.rwrite("big", strings.Repeat("b", hashFrom))
			r.nas.mu.Lock()
			r.nas.mkdirs("/empty") // listed as empty, so it gets a second look
			r.nas.mu.Unlock()
			os.Remove(filepath.Join(r.root, "gone"))
			if c.kind == "access" {
				r.nas.mu.Lock()
				r.nas.session++
				r.nas.mu.Unlock()
			}
			r.nas.setHook(func(kind, p string) string {
				if kind == c.kind && p == c.path {
					return "hang"
				}
				return ""
			})
			done := make(chan error, 1)
			go func() { _, err := r.e.Cycle(context.Background()); done <- err }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("no error")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("hangs")
			}
			r.nas.setHook(nil)
			r.settle()
			r.want(nil)
		})
	}
}

func TestResume(t *testing.T) {
	r := newRig(t)
	big := strings.Repeat("abcdefgh", 40) // 20 chunks
	r.write("up", big)
	n := 0
	r.nas.setHook(func(kind, p string) string {
		if kind == "upload" && p == "/up" {
			if n++; n == 11 {
				return "lose" // stored, but we never hear of it
			}
		}
		return ""
	})
	if _, err := r.e.Cycle(context.Background()); err == nil {
		t.Fatal("no error from the broken connection")
	}
	r.restart()
	in := r.nas.received()
	r.settle()
	r.want(map[string]string{"up": big})
	if sent := r.nas.received() - in; sent > len(big)/2 {
		t.Fatalf("sent %d of %d bytes again", sent, len(big))
	}
}

func TestLostFirstChunkReply(t *testing.T) {
	r := newRig(t)
	r.write("f", strings.Repeat("A", 16)+strings.Repeat("B", 16))
	lost := false
	r.nas.setHook(func(kind, p string) string {
		if kind == "upload" && p == "/f" && !lost {
			lost = true
			return "lose"
		}
		return ""
	})
	_, _ = r.e.Cycle(context.Background())
	r.settle()
	r.want(map[string]string{"f": strings.Repeat("A", 16) + strings.Repeat("B", 16)})
}

func TestLongTransfersYield(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Slice = time.Nanosecond })
	r.write("big", strings.Repeat("x", 100))
	if res := r.cycle(); res.Waiting != 1 {
		t.Fatalf("%+v", res)
	}
	r.write("small", "s")
	r.cycle()
	if _, m := r.trees(); m["small"] != "s" || m["big"] != "" {
		t.Fatalf("NAS: %q", m)
	}
	r.settle()
	r.want(nil)
}

// A download that stops at the end of a run, or that the NAS's checksum rejects,
// changes nothing on the NAS, so the next run keeps the saved listing.
func TestUnfinishedDownloadKeepsListing(t *testing.T) {
	for name, set := range map[string]func(*rig){
		"slice":    func(r *rig) { r.e.cfg.Slice = time.Nanosecond },
		"checksum": func(r *rig) { r.nas.wrongHash = map[string]bool{r.rpath("f"): true} },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, func(c *Config) { c.Remote = "public" })
			r.rwrite("d/f", "x")
			r.settle()
			r.rwrite("f", strings.Repeat("1", hashFrom))
			r.nas.mu.Lock()
			set(r)
			r.nas.mu.Unlock()
			lists := func() int { r.nas.mu.Lock(); defer r.nas.mu.Unlock(); return r.nas.calls["list request"] }
			if res := r.cycle(); res.Waiting != 1 {
				t.Fatalf("the download finished: %+v", res)
			}
			before := lists()
			r.cycle()
			if lists() != before {
				t.Fatal("listed in full after a download that changed nothing on the NAS")
			}
		})
	}
}

func TestEditDuringTransfer(t *testing.T) {
	r := newRig(t)
	r.write("up", strings.Repeat("1", 64))
	r.rwrite("both", "one")
	r.settle()
	r.write("up", strings.Repeat("2", 64))
	edited := false
	r.nas.setHook(func(kind, p string) string {
		if kind == "upload" && p == "/up" && !edited {
			edited = true
			r.write("up", strings.Repeat("3", 64))
		}
		return ""
	})
	r.cycle()
	if _, m := r.trees(); m["up"] != strings.Repeat("1", 64) {
		t.Fatalf("a mixed file went live: %q", m["up"])
	}
	r.settle()
	// Someone edits on the NAS while our upload of the same file is under way.
	r.write("both", strings.Repeat("mine", 10))
	raced := false
	r.nas.setHook(func(kind, p string) string {
		if kind == "upload" && p == "/both" && !raced {
			raced = true
			r.nas.files["/both"] = &node{data: "theirs", time: r.nas.tick()}
		}
		return ""
	})
	r.settle()
	r.want(nil)
	l, _ := r.trees()
	if l["both"] != "theirs" || len(l) != 3 {
		t.Fatalf("got %q", l)
	}
}

func TestBadFileDoesNotBlockOthers(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Backoff = time.Hour })
	r.rwrite("bad", "x")
	r.rwrite("good", "yy")
	r.nas.setHook(func(kind, p string) string {
		if p == "/bad" && kind == "download" {
			return "drop"
		}
		return ""
	})
	_, _ = r.e.Cycle(context.Background())
	res := r.cycle()
	if l, _ := r.trees(); l["good"] != "yy" || res.Failed["bad"] == "" {
		t.Fatalf("local %q failed %q", l, res.Failed)
	}
}

func TestSessionRenewalIgnoredAndLinks(t *testing.T) {
	r := newRig(t)
	r.write("d/.DS_Store", "junk")
	r.write("d/a", "a")
	r.write("b", "b")
	r.write("c", "c")
	if err := os.Symlink("/etc/passwd", filepath.Join(r.root, "link")); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.nas.mu.Lock()
	r.nas.session++
	r.nas.mu.Unlock()
	r.rwrite("d/Thumbs.db", "junk")
	r.cycle()
	if _, m := r.trees(); m["link"] != "" || r.nas.files["/d/.DS_Store"] != nil {
		t.Fatalf("NAS: %q", m)
	}
	os.RemoveAll(filepath.Join(r.root, "d"))
	r.settle()
	if r.nas.files["/d"] != nil {
		t.Fatal("ignored files blocked a deletion")
	}
}

func TestLostDatabaseIsHarmless(t *testing.T) {
	r := newRig(t)
	r.write("a", "a")
	r.write("d/b", "b")
	r.settle()
	r.e.Close()
	for _, s := range []string{"", "-wal", "-shm"} {
		os.Remove(r.cfg.DBFile + s)
	}
	r.open()
	r.settle()
	r.want(map[string]string{"a": "a", "d": "<dir>", "d/b": "b"})
}

func TestEmptyListingIsDoubted(t *testing.T) {
	r := newRig(t)
	r.write("d/a", "a")
	r.write("b", "b")
	r.write("c", "c")
	r.settle()
	r.nas.setHook(func(kind, p string) string {
		if kind == "list" && p == "/d" {
			return "empty"
		}
		return ""
	})
	if _, err := r.e.Cycle(context.Background()); err == nil {
		t.Fatal("believed an empty listing of a full folder")
	}
	r.want(nil)
}

func TestFolderDeleteSparesNewArrivals(t *testing.T) {
	r := newRig(t)
	for _, f := range []string{"d/a", "x", "y", "z"} {
		r.write(f, f)
	}
	r.settle()
	os.RemoveAll(filepath.Join(r.root, "d"))
	r.nas.setHook(func(kind, p string) string {
		if kind == "manageattributes" && p == "/d" { // after the scan, before the delete
			r.nas.files["/d/new"] = &node{data: "just arrived", time: r.nas.tick()}
			r.nas.hook = nil
		}
		return ""
	})
	r.settle()
	r.want(nil)
	if l, _ := r.trees(); l["d/new"] != "just arrived" {
		t.Fatalf("got %q", l)
	}
}

func TestDownloadChangedMidway(t *testing.T) {
	big := strings.Repeat("1", hashFrom)
	for _, c := range []struct{ name, kind, data string }{
		{"small file, as the download starts", "download", "short"},
		{"large file, as the download starts", "download", big},
		{"large file, after the data", "info", big},
		// A small file is not looked at again after its data: if it changes then, the
		// next run sees a new time on the NAS and downloads it again.
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			r.rwrite("f", c.data)
			now := strings.Repeat("2", len(c.data))
			r.nas.setHook(func(kind, p string) string {
				if kind == c.kind && p == "/f" {
					r.nas.files["/f"] = &node{data: now, time: r.nas.tick()}
					r.nas.hook = nil
				}
				return ""
			})
			r.cycle()
			if l, _ := r.trees(); l["f"] != "" {
				t.Fatal("download went live unchecked")
			}
			r.settle()
			r.want(map[string]string{"f": now})
		})
	}
}

func TestCorruptDownloadIsCaught(t *testing.T) {
	r := newRig(t)
	r.rwrite("f", strings.Repeat("1", hashFrom))
	r.nas.setHook(func(kind, p string) string {
		if kind == "info" { // as if the bytes got damaged on the way
			f := r.nas.files["/f"]
			r.nas.files["/f"] = &node{data: strings.Repeat("2", hashFrom), time: f.time}
			r.nas.hook = nil
		}
		return ""
	})
	res := r.cycle()
	if l, _ := r.trees(); l["f"] != "" || !strings.Contains(res.Failed["f"], "checksum") {
		t.Fatalf("damaged download went live, or was not reported: %v", res.Failed)
	}
	r.settle()
	r.want(map[string]string{"f": strings.Repeat("2", hashFrom)})
}

// Above hashUpTo the NAS's checksum is never plain SHA-1, so such a file is not
// checked against it, and one download is enough.
func TestBigFileSkipsNASChecksum(t *testing.T) {
	r := newRig(t)
	big := strings.Repeat("1", hashUpTo+1)
	r.rwrite("f", big)
	r.nas.mu.Lock()
	r.nas.wrongHash = map[string]bool{"/f": true}
	r.nas.mu.Unlock()
	n := 0
	r.nas.setHook(func(kind, p string) string {
		if kind == "download" && p == "/f" {
			n++
		}
		return ""
	})
	res := r.cycle()
	if l, _ := r.trees(); l["f"] != big || len(res.Failed) > 0 || n != 1 {
		t.Fatalf("a big file took %d downloads: %v", n, res.Failed)
	}
}

// TestWrongNASChecksum: some intact files have a checksum on the NAS that does not
// fit them. Two downloads that agree are kept; downloads that differ never are.
func TestWrongNASChecksum(t *testing.T) {
	r := newRig(t)
	r.rwrite("f", strings.Repeat("1", hashFrom))
	r.rwrite("g", strings.Repeat("1", hashFrom))
	r.nas.mu.Lock()
	r.nas.wrongHash = map[string]bool{"/f": true, "/g": true}
	r.nas.mu.Unlock()
	n := 0
	r.nas.setHook(func(kind, p string) string {
		if kind == "download" && p == "/g" { // damaged differently on every trip
			n++
			f := r.nas.files["/g"]
			r.nas.files["/g"] = &node{data: strings.Repeat(fmt.Sprint(n%10), hashFrom), time: f.time}
		}
		return ""
	})
	res := r.cycle()
	if l, _ := r.trees(); l["f"] != "" || !strings.Contains(res.Failed["f"], "checksum") {
		t.Fatalf("a download the NAS's checksum rejects went live at once: %v", res.Failed)
	}
	for range 4 {
		r.e.failMu.Lock()
		for _, f := range r.e.failures {
			f.next = time.Now()
		}
		r.e.failMu.Unlock()
		r.cycle()
	}
	l, _ := r.trees()
	if l["f"] != strings.Repeat("1", hashFrom) {
		t.Fatal("an intact file with a wrong NAS checksum was never kept")
	}
	if l["g"] != "" {
		t.Fatal("downloads that differ were kept")
	}
}

func TestIndexSavesListing(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Remote = "public" })
	for i := range 30 {
		r.rwrite(fmt.Sprintf("d%d/f", i), "x")
	}
	r.settle()
	lists := func() int { r.nas.mu.Lock(); defer r.nas.mu.Unlock(); return r.nas.calls["list request"] }
	before := lists()
	r.cycle()
	if lists() != before {
		t.Fatal("listed in full though the index did not change")
	}
	r.rwrite("d1/new", "y") // changes the index
	r.cycle()
	if n := lists() - before; n == 0 || n > 6 {
		t.Fatalf("%d list requests for 31 folders", n)
	}
	r.want(nil)

	// A rename here changes nothing in the index, so the next run must list.
	if err := os.Rename(filepath.Join(r.root, "d2"), filepath.Join(r.root, "d2-r")); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.want(nil)

	// A rename there does not show until the next full listing.
	r.nas.mu.Lock()
	r.nas.rename(r.rpath("d3"), r.rpath("d3-r"))
	r.nas.mu.Unlock()
	r.cycle()
	if l, _ := r.trees(); l["d3/f"] == "" {
		t.Fatal("saw a rename the index does not show")
	}
	r.e.cfg.FullList = 0
	r.settle()
	r.want(nil)
}

// TestRandomised edits both sides at random over a link that keeps breaking,
// then checks that the sides agree and that no version anybody wrote is lost.
func TestRandomised(t *testing.T) {
	seeds := 150
	if testing.Short() {
		seeds = 20
	}
	if v, err := strconv.Atoi(os.Getenv("OLC_TEST_SEEDS")); err == nil {
		seeds = v
	}
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(int64(seed)))
			r := newRig(t, func(c *Config) {
				if seed%2 == 1 {
					c.Remote = "public"
				}
				c.Keep = seed%4 >= 2
			})
			r.nas.rng = rand.New(rand.NewSource(int64(seed) + 1e6))
			names := []string{"a", "b.txt", "d/a", "d/b.txt", "d/e/c", "f/a", "f", "d/e"}
			live := map[string]bool{} // every version that must exist somewhere
			version := 0
			for round := range 8 {
				for range 1 + rng.Intn(5) {
					name := names[rng.Intn(len(names))]
					version++
					data := fmt.Sprintf("v%d-%s", version, strings.Repeat("x", rng.Intn(60)))
					abs := filepath.Join(r.root, name)
					switch rng.Intn(6) {
					case 0, 1: // write here
						if fi, err := os.Stat(abs); err == nil && fi.IsDir() {
							continue
						}
						if fi, err := os.Stat(filepath.Dir(abs)); err == nil && !fi.IsDir() {
							continue
						}
						if fi, err := os.Stat(filepath.Dir(filepath.Dir(abs))); err == nil && !fi.IsDir() {
							continue
						}
						if old, err := os.ReadFile(abs); err == nil {
							delete(live, string(old)) // overwritten on purpose
						}
						r.write(name, data)
						live[data] = true
					case 2, 3: // write there
						r.nas.mu.Lock()
						f, parent := r.nas.files[r.rpath(name)], r.nas.files[path.Dir(r.rpath(name))]
						grand := r.nas.files[path.Dir(path.Dir(r.rpath(name)))]
						bad := (f != nil && f.dir) || (parent != nil && !parent.dir) || (grand != nil && !grand.dir)
						if !bad && f != nil {
							delete(live, f.data)
						}
						r.nas.mu.Unlock()
						if !bad {
							r.rwrite(name, data)
							live[data] = true
						}
					case 4: // delete on one side; the recycle bin still counts as kept
						if rng.Intn(2) == 0 {
							_ = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
								if err == nil && !d.IsDir() {
									b, _ := os.ReadFile(p)
									delete(live, string(b))
								}
								return nil
							})
							os.RemoveAll(abs)
						} else {
							r.rremove(name)
						}
					case 5: // rename here
						to := filepath.Join(r.root, names[rng.Intn(len(names))]+"-r")
						if _, err := os.Lstat(to); err == nil {
							continue
						}
						if fi, err := os.Stat(filepath.Dir(to)); err != nil || !fi.IsDir() {
							continue
						}
						_ = os.Rename(abs, to)
					}
				}
				r.nas.mu.Lock()
				r.nas.dropRate = []float64{0, 0.05, 0.2}[rng.Intn(3)]
				r.nas.mu.Unlock()
				for range 1 + rng.Intn(4) {
					res, _ := r.e.Cycle(context.Background())
					if res.DeleteID != "" && rng.Intn(2) == 0 {
						if err := r.e.st.set("approved_deletion", res.DeleteID); err != nil {
							t.Fatal(err)
						}
					}
					if rng.Intn(4) == 0 {
						r.restart()
					}
				}
				if round%2 == 0 {
					continue // let changes pile up on a half-finished sync
				}
				r.nas.mu.Lock()
				r.nas.dropRate = 0
				r.nas.mu.Unlock()
				for i := 0; ; i++ {
					res, err := r.e.Cycle(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					if res.DeleteID != "" {
						if err := r.e.st.set("approved_deletion", res.DeleteID); err != nil {
							t.Fatal(err)
						}
						continue
					}
					if res.Done == 0 && res.Waiting == 0 {
						break
					}
					if i > 30 {
						t.Fatalf("never settles: %+v", res)
					}
				}
				r.wantKept()
				have := map[string]bool{}
				l, m := r.trees()
				for _, c := range m {
					have[c] = true
				}
				if r.cfg.Keep && len(r.nas.asked) > 0 {
					t.Fatalf("deleted on the NAS: %q", r.nas.asked)
				}
				for _, c := range l {
					have[c] = true
				}
				for _, c := range append(r.trashed(), r.nas.recycled...) {
					have[c] = true
				}
				for v := range live {
					if !have[v] {
						t.Fatalf("round %d lost %q\nboth sides: %q", round, v, l)
					}
				}
			}
		})
	}
}

// TestNothingGoesIntoAMissingFolder: the NAS would make the folder by itself, and
// then never index it or what is in it.
func TestNothingGoesIntoAMissingFolder(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Remote = "public"; c.Backoff = time.Hour })
	r.write("a/b/f", "x")
	r.nas.setHook(func(kind, p string) string {
		if kind == "managemkdir" && p == r.rpath("a") {
			return "drop"
		}
		return ""
	})
	if _, err := r.e.Cycle(context.Background()); err == nil {
		t.Fatal("no error from a dropped request")
	}
	r.nas.setHook(nil)
	r.nas.mu.Lock()
	r.nas.calls = map[string]int{}
	r.nas.mu.Unlock()
	r.cycle() // "a" waits before it is tried again
	r.nas.mu.Lock()
	made, sent := r.nas.calls["managemkdir"], r.nas.calls["upload"]
	r.nas.mu.Unlock()
	if made != 0 || sent != 0 {
		t.Fatalf("%d folders made and %d uploads with the outer folder missing", made, sent)
	}
	r.e.failures["a"].next = time.Now()
	r.settle()
	r.want(nil)

	// A failure of a folder that is settled since must not hold back what is in it.
	r.e.failures["a"] = &failure{count: 1, next: time.Now().Add(time.Hour)}
	r.write("a/new", "y")
	r.settle()
	r.want(nil)
}

func TestFullListingMoreOftenWhenCaughtUp(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Remote = "public" })
	r.rwrite("d/f", "x")
	r.settle()
	r.nas.mu.Lock()
	r.nas.rename(r.rpath("d/f"), r.rpath("d/g"))
	r.nas.mu.Unlock()
	r.e.cacheAt = time.Now().Add(-r.e.cfg.FullList / 2)
	r.e.behind = true
	r.cycle()
	if l, _ := r.trees(); l["d/f"] == "" {
		t.Fatal("listed in full while work was waiting")
	}
	r.e.behind = false
	r.cycle()
	if l, _ := r.trees(); l["d/g"] == "" || l["d/f"] != "" {
		t.Fatalf("rename not seen once caught up: %v", l)
	}
}
