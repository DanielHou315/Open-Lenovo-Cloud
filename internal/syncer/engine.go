// Package syncer keeps a local folder and a NAS folder in sync, in both
// directions, over a slow and unreliable link. See docs/sync.md.
package syncer

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/DanielHou315/open-lenovo-cloud/internal/oneapi"
)

const (
	markerName = ".olc-sync"
	tmpDir     = ".olc-tmp"
	trashDir   = ".olc-trash"

	maxChunk   = 1 << 20 // larger upload requests often stall on the NAS before it replies
	firstChunk = 1 << 20
)

var (
	// ErrMarker means one side is not the folder that was synced before.
	ErrMarker = errors.New("sync marker missing or different")

	errChanged = errors.New("changed while syncing; will look again")
	errSlice   = errors.New("continues in the next run")
	errCorrupt = errors.New("the download does not match the NAS's checksum; will try again")
)

// Config sets up an Engine. Zero values get defaults.
type Config struct {
	Root   string // local folder
	Remote string // folder on the NAS, default "/" (the personal space); shared ones look like "public"
	DBFile string
	Keep   bool // what is deleted or moved away in Root stays on the NAS
	API    *oneapi.Client
	Logf   func(string, ...any)

	Settle       time.Duration // a file modified more recently than this is still being written
	Slice        time.Duration // a run starts no new transfer after this, so new changes get noticed
	ChunkTarget  time.Duration // chunk size adapts to take about this long
	ChunkTimeout time.Duration
	IdleTimeout  time.Duration // a download that receives nothing for this long is dead
	TrashKeep    time.Duration
	MinFree      int64         // bytes to leave free on the local disk
	Transfers    int           // large files at once; small ones get as many again
	FullList     time.Duration // a space with a change index is still listed in full this often while
	//                              work is waiting, and four times as often once it has caught up
	MinChunk int64
	Backoff  time.Duration // first wait after a file fails; doubles each time
}

func (c *Config) defaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&c.Settle, 3*time.Second)
	def(&c.Slice, 10*time.Minute)
	def(&c.FullList, time.Hour)
	def(&c.ChunkTarget, 20*time.Second)
	def(&c.ChunkTimeout, 3*time.Minute)
	def(&c.IdleTimeout, time.Minute)
	def(&c.Backoff, time.Minute)
	def(&c.TrashKeep, 30*24*time.Hour)
	if c.Remote == "" {
		c.Remote = "/"
	}
	if c.MinFree == 0 {
		c.MinFree = 1 << 30
	}
	if c.MinChunk == 0 {
		c.MinChunk = 256 << 10
	}
	if c.Transfers == 0 {
		c.Transfers = 3
	}
	if c.Logf == nil {
		c.Logf = func(string, ...any) {}
	}
}

// Engine runs sync cycles. It is not safe for concurrent use.
type Engine struct {
	cfg      Config
	st       *store
	chunkMu  sync.Mutex
	chunk    int64
	failMu   sync.Mutex
	failures map[string]*failure
	mismatch map[string]string // path -> SHA-1, size and time of a download the NAS's checksum rejected

	// The last full NAS listing, while the change index says it still holds.
	cache     map[string]Remote
	cacheMark string
	cacheAt   time.Time
	behind    bool        // the last cycle left work waiting
	stale     atomic.Bool // this cycle changed, or found changes on, the NAS

	progMu sync.Mutex
	prog   Progress
}

// Progress describes the cycle in progress.
type Progress struct {
	Phase      string    `json:"phase"` // "scanning", "listing the NAS", "transferring", "done"
	Listed     int       `json:"folders_listed"`
	Planned    int       `json:"transfers_planned"`
	Done       int       `json:"transfers_done"`
	Bytes      int64     `json:"bytes_done"`
	TotalBytes int64     `json:"bytes_planned"`
	Started    time.Time `json:"started"` // of the current phase
	Updated    time.Time `json:"updated"` // last time anything moved
}

// Progress returns a snapshot. It is safe to call while a cycle runs.
func (e *Engine) Progress() Progress {
	e.progMu.Lock()
	defer e.progMu.Unlock()
	return e.prog
}

func (e *Engine) progress(f func(*Progress)) {
	e.progMu.Lock()
	defer e.progMu.Unlock()
	f(&e.prog)
	e.prog.Updated = time.Now()
}

func (e *Engine) phase(name string) {
	e.progress(func(p *Progress) {
		listed := p.Listed
		if name == "scanning" { // a new cycle
			listed = 0
		}
		*p = Progress{Phase: name, Listed: listed, Started: time.Now()}
	})
}

type failure struct {
	count int
	next  time.Time
	msg   string
}

// Result summarises a cycle.
type Result struct {
	Tracked   int               `json:"tracked_files"`
	Kept      int               `json:"kept_files"` // on the NAS only, on purpose
	Done      int               `json:"changes_applied"`
	Waiting   int               `json:"changes_waiting"`       // still in transfer, busy or backing off
	Paused    int               `json:"transfers_paused"`      // subset of Waiting: resume right away
	Conflicts []string          `json:"conflicts,omitempty"`   // new conflict copies
	Failed    map[string]string `json:"failed,omitempty"`      // path -> reason
	Deletions []string          `json:"deletions,omitempty"`   // held back until approved
	DeleteID  string            `json:"deletion_id,omitempty"` // what to approve
}

func New(cfg Config) (*Engine, error) {
	cfg.defaults()
	st, err := openStore(cfg.DBFile)
	if err != nil {
		return nil, err
	}
	return &Engine{cfg: cfg, st: st, chunk: firstChunk, failures: map[string]*failure{}, mismatch: map[string]string{}}, nil
}

func (e *Engine) Close() error { return e.st.db.Close() }

// SetAPI replaces the NAS connection.
func (e *Engine) SetAPI(api *oneapi.Client) { e.cfg.API = api }

// Approve allows the held-back deletion with this ID, once.
func Approve(dbFile, id string) error {
	st, err := openStore(dbFile)
	if err != nil {
		return err
	}
	defer st.db.Close()
	return st.set("approved_deletion", id)
}

// Fetch makes files that were kept on the NAS only come back in the next cycle, for
// one path or, with "", for all. It returns their number.
func Fetch(dbFile, rel string) (int, error) {
	st, err := openStore(dbFile)
	if err != nil {
		return 0, err
	}
	defer st.db.Close()
	return st.unkeep(rel)
}

func (e *Engine) abs(rel string) string { return filepath.Join(e.cfg.Root, filepath.FromSlash(rel)) }

func (e *Engine) rpath(rel string) string { return path.Join(e.cfg.Remote, rel) }

// IsNet reports whether err means the connection failed, rather than one file or folder.
func IsNet(err error) bool {
	var ae *oneapi.Error
	var pe *fs.PathError
	var le *os.LinkError
	switch {
	case err == nil, errors.Is(err, errChanged), errors.Is(err, errSlice), errors.Is(err, errCorrupt), errors.Is(err, oneapi.ErrUploadGone),
		errors.As(err, &pe), errors.As(err, &le), errors.Is(err, fs.ErrNotExist), errors.Is(err, errLocal):
		return false
	case oneapi.IsAuth(err):
		return true
	case errors.As(err, &ae):
		return false
	}
	return true
}

var errLocal = errors.New("local problem")

// Cycle compares both sides once and applies the differences. An error means the
// connection or a safety check failed, and nothing is assumed about unseen files.
func (e *Engine) Cycle(ctx context.Context) (Result, error) {
	var res Result
	if err := e.checkMarkers(ctx); err != nil {
		return res, err
	}
	base, err := e.st.load()
	if err != nil {
		return res, err
	}
	e.phase("scanning")
	defer e.progress(func(p *Progress) { p.Phase = "done" })
	local, err := e.scanLocal(ctx, base)
	if err != nil {
		return res, fmt.Errorf("scan local folder: %w", err)
	}
	e.phase("listing the NAS")
	remote, err := e.listRemote(ctx)
	if err != nil {
		return res, fmt.Errorf("scan NAS: %w", err)
	}
	for _, l := range local {
		if l.Busy {
			res.Waiting++
		}
	}

	ops := Plan(local, remote, base, e.cfg.Keep)
	files, id := MassDeletion(ops, base)
	ok, err := e.approved(files, id)
	if err != nil {
		return res, err
	}
	if id != "" {
		if !ok {
			res.Deletions, res.DeleteID = files, id
			kept := ops[:0]
			for _, op := range ops {
				if !isDelete(op.Kind) {
					kept = append(kept, op)
				}
			}
			ops = kept
			e.cfg.Logf("holding back %d deletions until approved (%s)", len(files), id)
		}
	}

	e.stale.Store(false)
	err = e.run(ctx, ops, &res)
	e.behind = res.Waiting > 0
	if e.stale.Load() {
		e.cache = nil
	}
	if err != nil {
		return res, err
	}
	e.purgeTrash()
	res.Failed = map[string]string{}
	e.failMu.Lock()
	for p, f := range e.failures {
		res.Failed[p] = f.msg
	}
	e.failMu.Unlock()
	base, err = e.st.load()
	for _, b := range base {
		switch {
		case b.Dir:
		case b.Kept:
			res.Kept++
		default:
			res.Tracked++
		}
	}
	return res, err
}

// approved reports whether this deletion may go ahead. Approval covers the files it
// was given for until they are gone, so an interrupted deletion can continue.
func (e *Engine) approved(files []string, id string) (bool, error) {
	if id == "" {
		return true, e.st.set("approved_files", "")
	}
	ok, err := e.st.get("approved_deletion")
	if err != nil {
		return false, err
	}
	if ok == id {
		b, err := json.Marshal(files)
		if err != nil {
			return false, err
		}
		return true, e.st.set("approved_files", string(b))
	}
	list, err := e.st.get("approved_files")
	if err != nil || list == "" {
		return false, err
	}
	var before []string
	if err := json.Unmarshal([]byte(list), &before); err != nil {
		return false, err
	}
	set := map[string]bool{}
	for _, f := range before {
		set[f] = true
	}
	for _, f := range files {
		if !set[f] {
			return false, nil
		}
	}
	return true, nil
}

// checkMarkers refuses to run unless both folders carry the same ID. An
// unmounted disk or another account would otherwise look like mass deletion.
func (e *Engine) checkMarkers(ctx context.Context) error {
	want, err := e.st.get("marker")
	if err != nil {
		return err
	}
	fi, err := os.Stat(e.cfg.Root)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMarker, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %s is not a folder", ErrMarker, e.cfg.Root)
	}
	lb, err := os.ReadFile(e.abs(markerName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	here, there := strings.TrimSpace(string(lb)), ""
	ctx, cancel := context.WithTimeout(ctx, e.cfg.IdleTimeout) // Open has no limit of its own
	defer cancel()
	if rc, err := e.cfg.API.Open(ctx, e.rpath(markerName), 0); err == nil {
		b, rerr := io.ReadAll(io.LimitReader(rc, 256))
		rc.Close()
		if rerr != nil {
			return rerr
		}
		there = strings.TrimSpace(string(b))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if want != "" {
		if here != want {
			return fmt.Errorf("%w in the local folder %s", ErrMarker, e.cfg.Root)
		}
		if there != want {
			return fmt.Errorf("%w on the NAS", ErrMarker)
		}
		return nil
	}

	// First run with this database.
	id := there
	if id == "" {
		var b [16]byte
		_, _ = rand.Read(b[:])
		id = hex.EncodeToString(b[:])
	}
	if here != "" && here != id {
		return fmt.Errorf("%w: %s was synced with another NAS", ErrMarker, e.cfg.Root)
	}
	if there == "" {
		// An upload would create a missing folder, hiding a typing error.
		if e.cfg.Remote != "/" {
			if _, err := e.cfg.API.Stat(ctx, e.cfg.Remote); errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("%w: there is no folder %s on the NAS", ErrMarker, e.cfg.Remote)
			} else if err != nil {
				return err
			}
		}
		data := []byte(id + "\n")
		if _, err := e.cfg.API.UploadChunk(ctx, oneapi.Chunk{Dir: e.rpath(""), Name: markerName, Total: int64(len(data)), Data: data}); err != nil {
			return err
		}
	}
	if err := os.WriteFile(e.abs(markerName), []byte(id+"\n"), 0o644); err != nil {
		return err
	}
	return e.st.set("marker", id)
}

func hashFile(ctx context.Context, name string) (string, error) {
	return sumFile(ctx, name, sha256.New())
}

func sumFile(ctx context.Context, name string, h hash.Hash) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := f.Read(buf)
		h.Write(buf[:n])
		if err == io.EOF {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if err != nil {
			return "", err
		}
	}
}

func (e *Engine) scanLocal(ctx context.Context, base map[string]Base) (map[string]Local, error) {
	out := map[string]Local{}
	err := filepath.WalkDir(e.cfg.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && p != e.cfg.Root {
				return nil // deleted while scanning
			}
			return err // never mistake an unreadable folder for an empty one
		}
		if p == e.cfg.Root {
			return nil
		}
		relOS, err := filepath.Rel(e.cfg.Root, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		if ignored(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			out[rel] = Local{Dir: true}
			return nil
		}
		fi, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			out[rel] = Local{Other: true}
			return nil
		}
		l := Local{Size: fi.Size(), MTime: fi.ModTime().UnixNano()}
		if b, ok := base[rel]; ok && !b.Dir && b.Size == l.Size && b.LocalMTime == l.MTime {
			l.Hash = b.Hash
		} else if age := time.Since(fi.ModTime()); age >= 0 && age < e.cfg.Settle {
			l.Busy = true
		} else if l.Hash, err = hashFile(ctx, p); err != nil {
			if ctx.Err() != nil {
				return err
			}
			e.cfg.Logf("cannot read %s: %v", rel, err)
			l.Busy = true
		} else if !sameLocal(p, &l) {
			l.Busy = true
		}
		out[rel] = l
		return nil
	})
	return out, err
}

// sameLocal reports whether the file still looks as scanned (nil: absent).
func sameLocal(name string, l *Local) bool {
	fi, err := os.Lstat(name)
	if l == nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return err == nil && fi.Mode().IsRegular() && fi.Size() == l.Size && fi.ModTime().UnixNano() == l.MTime
}

// listBatch is how many folders one listing request asks for.
const listBatch = 20

// indexed tells whether the NAS keeps a change index for a space.
func indexed(remote string) bool { return remote == "public" || strings.HasPrefix(remote, "public/") }

// listRemote returns the NAS side. Where the NAS keeps a change index, it lists
// in full only if the index changed, this engine changed something on the NAS, or
// FullList has passed. The index misses renames and moves, and files in folders
// it never saw made (see oneapi.Client.IndexMark); only a full listing shows them.
func (e *Engine) listRemote(ctx context.Context) (map[string]Remote, error) {
	if !indexed(e.cfg.Remote) {
		return e.scanRemote(ctx)
	}
	mark, err := e.cfg.API.IndexMark(ctx)
	if err != nil {
		if IsNet(err) || oneapi.IsAuth(err) {
			return nil, err
		}
		e.cache = nil
		return e.scanRemote(ctx) // no usable index: list every time
	}
	every := e.cfg.FullList
	if !e.behind {
		every /= 4 // nothing to transfer: the link has time to spare
	}
	if e.cache != nil && mark == e.cacheMark && time.Since(e.cacheAt) < every {
		return maps.Clone(e.cache), nil
	}
	e.cache = nil
	remote, err := e.scanRemote(ctx)
	if err != nil {
		return nil, err
	}
	e.cache, e.cacheMark, e.cacheAt = remote, mark, time.Now()
	return maps.Clone(remote), nil
}

// scanRemote lists the NAS side. Four requests are always under way, each for
// several folders if there are enough waiting: that saves time on small folders,
// while large ones are limited by the link anyway.
func (e *Engine) scanRemote(ctx context.Context) (map[string]Remote, error) {
	const workers = 4
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var (
		mu      sync.Mutex
		cond    = sync.NewCond(&mu)
		out     = map[string]Remote{}
		pending = []string{""}
		busy    int
		wg      sync.WaitGroup
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer cond.Broadcast()
			for {
				mu.Lock()
				for len(pending) == 0 && busy > 0 && ctx.Err() == nil {
					cond.Wait()
				}
				if len(pending) == 0 || ctx.Err() != nil {
					mu.Unlock()
					return
				}
				free := workers - busy // share what waits among the free
				n := min(listBatch, (len(pending)+free-1)/free)
				batch := slices.Clone(pending[:n])
				pending = pending[n:]
				busy++
				mu.Unlock()

				sub, err := e.listBatch(ctx, batch, &mu, out)
				mu.Lock()
				busy--
				if err != nil {
					cancel(err)
				}
				pending = append(pending, sub...)
				mu.Unlock()
				cond.Broadcast()
			}
		}()
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// listBatch lists some folders in one request and returns their subfolders.
func (e *Engine) listBatch(ctx context.Context, batch []string, mu *sync.Mutex, out map[string]Remote) ([]string, error) {
	dirs := make([]string, len(batch))
	for i, rel := range batch {
		dirs[i] = e.rpath(rel)
	}
	got, err := e.cfg.API.ListMany(ctx, dirs)
	e.progress(func(p *Progress) { p.Listed += len(batch) })
	if err != nil {
		return nil, err
	}
	var subs []string
	for i, rel := range batch {
		sub, err := e.readDir(ctx, rel, dirs[i], got[dirs[i]], mu, out)
		if err != nil {
			return nil, err
		}
		subs = append(subs, sub...)
	}
	return subs, nil
}

// readDir records one listed folder in out and returns its subfolders.
func (e *Engine) readDir(ctx context.Context, rel, dir string, es []oneapi.Entry, mu *sync.Mutex, out map[string]Remote) ([]string, error) {
	if len(es) == 0 {
		// A folder that is missing or unreadable also lists as empty.
		st, err := e.cfg.API.Stat(ctx, dir)
		if err == nil && st.Files+st.Dirs > 0 {
			err = fmt.Errorf("nas listed %s as empty, but it is not", dir)
		}
		if err != nil {
			return nil, err
		}
	}
	mu.Lock()
	defer mu.Unlock()
	var sub []string
	self := out[rel]
	for _, en := range es {
		p := path.Join(rel, en.Name)
		if en.Name == "" || en.Name == "." || en.Name == ".." || strings.Contains(en.Name, "/") {
			return nil, fmt.Errorf("nas returned an invalid name %q in %s", en.Name, dir)
		}
		if ignored(p) {
			if en.IsDir() {
				self.IgnoredDirs++
			} else {
				self.IgnoredFiles++
			}
			continue
		}
		if en.IsDir() {
			out[p] = Remote{Dir: true}
			sub = append(sub, p)
		} else {
			out[p] = Remote{Size: en.Size, Time: en.Time}
		}
	}
	if rel != "" {
		self.Dir = true
		out[rel] = self
	}
	return sub, nil
}

func (e *Engine) run(ctx context.Context, ops []Op, res *Result) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	deadline := time.Now().Add(e.cfg.Slice)
	e.failMu.Lock()
	pending := map[string]bool{}
	for _, op := range ops {
		pending[op.Path] = true
	}
	for p := range e.failures {
		if !pending[p] { // settled some other way; it must not hold back what is in it
			delete(e.failures, p)
		}
	}
	e.failMu.Unlock()
	var mu sync.Mutex
	do := func(op Op) {
		if ctx.Err() != nil {
			return
		}
		if !e.ready(op.Path) {
			mu.Lock()
			res.Waiting++
			mu.Unlock()
			return
		}
		if touchesNAS(op.Kind) {
			e.stale.Store(true)
		}
		conflict, err := e.apply(ctx, op, deadline)
		// The listing may be out of date, unless a transfer only stopped for the next
		// run or was rejected by the NAS's checksum: neither changes the NAS.
		if err != nil && !errors.Is(err, errSlice) && !errors.Is(err, errCorrupt) {
			e.stale.Store(true)
		}
		if IsNet(err) {
			if ctx.Err() == nil { // one bad file must not block the others forever
				e.fail(op.Path, err)
			}
			cancel(fmt.Errorf("%s %s: %w", op.Kind, op.Path, err))
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err == nil:
			e.clearFailure(op.Path)
			if conflict != "" {
				res.Conflicts = append(res.Conflicts, conflict)
			}
			if op.Kind == Upload || op.Kind == Download || op.Kind == Merge {
				e.progress(func(p *Progress) { p.Done++ })
			}
			if op.Kind != Record && op.Kind != Forget {
				res.Done++
				e.cfg.Logf("%s: %s", op.Kind, op.Path)
			}
		case errors.Is(err, errChanged), errors.Is(err, errSlice):
			res.Waiting++
			if errors.Is(err, errSlice) {
				res.Paused++
			}
		default:
			res.Waiting++
			e.fail(op.Path, err)
		}
	}

	var transfers, last []Op
	for _, op := range ops {
		switch {
		case op.Kind == Upload || op.Kind == Download || op.Kind == Merge:
			transfers = append(transfers, op)
		case isDelete(op.Kind):
			last = append(last, op)
		default:
			do(op)
		}
	}
	size := func(op Op) int64 {
		if op.Kind == Upload {
			return op.Local.Size
		}
		return op.Remote.Size
	}
	sort.SliceStable(transfers, func(i, j int) bool { return size(transfers[i]) < size(transfers[j]) })
	e.phase("transferring")
	e.progress(func(p *Progress) {
		p.Planned = len(transfers)
		for _, op := range transfers {
			p.TotalBytes += size(op)
		}
	})
	// Small files are mostly waiting for replies, so more of them run at once.
	queue := make(chan Op)
	large := make(chan struct{}, e.cfg.Transfers)
	uploads := make(chan struct{}, 1) // the NAS takes uploads slower side by side
	var wg sync.WaitGroup
	for range 2 * e.cfg.Transfers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for op := range queue {
				switch {
				case size(op) >= smallFile && op.Kind == Upload:
					uploads <- struct{}{}
					do(op)
					<-uploads
				case size(op) >= smallFile:
					large <- struct{}{}
					do(op)
					<-large
				default:
					do(op)
				}
			}
		}()
	}
	for i, op := range transfers {
		// Large files check the time themselves; this stops a long queue of small
		// ones. Every run gets something done, however short Slice is.
		if i > 0 && time.Now().After(deadline) {
			mu.Lock()
			res.Waiting++
			res.Paused++
			mu.Unlock()
			continue
		}
		queue <- op
	}
	close(queue)
	wg.Wait()

	// Deepest first, so local folders are empty when their turn comes.
	sort.SliceStable(last, func(i, j int) bool {
		return strings.Count(last[i].Path, "/") > strings.Count(last[j].Path, "/")
	})
	for _, op := range last {
		do(op)
	}
	return context.Cause(ctx)
}

const (
	smallFile = 1 << 20  // smaller files count as small transfers
	hashFrom  = 4 << 20  // larger downloads are checked against the NAS's SHA-1,
	hashUpTo  = 10 << 20 // up to this size: above it, the NAS's checksum is not plain SHA-1
)

// touchesNAS tells whether an operation changes the NAS.
func touchesNAS(k Kind) bool {
	switch k {
	case MkdirRemote, MoveRemote, Upload, Merge, DeleteRemote:
		return true
	}
	return false
}

func (e *Engine) ready(p string) bool {
	e.failMu.Lock()
	defer e.failMu.Unlock()
	f := e.failures[p]
	return f == nil || time.Now().After(f.next)
}

// parentFailed tells whether a folder that p is in could not be made or synced.
func (e *Engine) parentFailed(p string) bool {
	e.failMu.Lock()
	defer e.failMu.Unlock()
	for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
		if e.failures[d] != nil {
			return true
		}
	}
	return false
}

func (e *Engine) clearFailure(p string) {
	e.failMu.Lock()
	defer e.failMu.Unlock()
	delete(e.failures, p)
}

func (e *Engine) fail(p string, err error) {
	e.failMu.Lock()
	defer e.failMu.Unlock()
	f := e.failures[p]
	if f == nil {
		f = &failure{}
		e.failures[p] = f
	}
	f.count++
	f.msg = err.Error()
	limit := time.Hour
	if IsNet(err) {
		limit = 4 * time.Minute
	}
	f.next = time.Now().Add(min(e.cfg.Backoff<<min(f.count-1, 6), limit))
	e.cfg.Logf("problem with %s (try %d): %v", p, f.count, err)
}

func (e *Engine) apply(ctx context.Context, op Op, deadline time.Time) (conflict string, err error) {
	name, rpath := e.abs(op.Path), e.rpath(op.Path)
	if (op.Kind == MkdirRemote || op.Kind == Upload) && e.parentFailed(op.Path) {
		// Inside a missing folder the NAS would make it implicitly, and it never
		// indexes a folder made that way, nor anything put in it later.
		return "", fmt.Errorf("%w: its folder is not on the NAS yet", errChanged)
	}
	switch op.Kind {
	case Forget:
		return "", e.st.forget(op.Path)
	case Keep:
		if !sameLocal(name, nil) {
			return "", errChanged
		}
		return "", e.st.keep(op.Path)
	case Record:
		if op.Local.Dir {
			return "", e.st.put(op.Path, Base{Dir: true})
		}
		return "", e.st.put(op.Path, Base{Size: op.Local.Size, Hash: op.Local.Hash, LocalMTime: op.Local.MTime, RemoteTime: op.Remote.Time})
	case SetAside:
		return e.setAside(op.Path)
	case MkdirLocal:
		if err := os.MkdirAll(name, 0o755); err != nil {
			return "", err
		}
		return "", e.st.put(op.Path, Base{Dir: true})
	case MkdirRemote:
		if _, err := e.cfg.API.Stat(ctx, rpath); errors.Is(err, fs.ErrNotExist) {
			err = e.cfg.API.Mkdir(ctx, rpath)
			if err != nil {
				return "", err
			}
		} else if err != nil {
			return "", err
		}
		return "", e.st.put(op.Path, Base{Dir: true})
	case MoveRemote:
		return "", e.moveRemote(ctx, op)
	case Upload:
		return "", e.upload(ctx, op, deadline)
	case Download, Merge:
		return e.download(ctx, op, deadline)
	case DeleteLocal:
		if !sameLocal(name, op.Local) {
			return "", errChanged
		}
		if err := os.Remove(name); err != nil {
			return "", err
		}
		return "", e.st.forget(op.Path)
	case RemoveLocalDir:
		return "", e.removeLocalDir(op.Path)
	case DeleteRemote:
		return "", e.deleteRemote(ctx, op)
	}
	return "", fmt.Errorf("unknown operation %d", op.Kind)
}

// sameRemote checks that the NAS still holds what the scan saw.
func (e *Engine) sameRemote(ctx context.Context, rel string, want *Remote) error {
	got, err := e.cfg.API.Stat(ctx, e.rpath(rel))
	if errors.Is(err, fs.ErrNotExist) {
		if want == nil {
			return nil
		}
		return errChanged
	}
	if err != nil {
		return err
	}
	if want == nil || got.IsDir() != want.Dir || (!want.Dir && (got.Size != want.Size || got.Time != want.Time)) {
		return errChanged
	}
	return nil
}

func (e *Engine) deleteRemote(ctx context.Context, op Op) error {
	if !op.Remote.Dir {
		if err := e.sameRemote(ctx, op.Path, op.Remote); err != nil {
			return err
		}
	} else {
		got, err := e.cfg.API.Stat(ctx, e.rpath(op.Path))
		if err != nil {
			return err
		}
		if !got.IsDir() || got.Files != op.WantFiles || got.Dirs != op.WantDirs {
			return errChanged // something new is in there
		}
	}
	if err := e.cfg.API.Recycle(ctx, e.rpath(op.Path)); err != nil {
		return err
	}
	return e.st.forget(op.Path)
}

func (e *Engine) moveRemote(ctx context.Context, op Op) error {
	if !sameLocal(e.abs(op.Path), op.Local) || !sameLocal(e.abs(op.From), nil) {
		return errChanged
	}
	if err := e.sameRemote(ctx, op.From, op.Remote); err != nil {
		return err
	}
	if err := e.sameRemote(ctx, op.Path, nil); err != nil {
		return err
	}
	if err := e.cfg.API.Move(ctx, e.rpath(op.From), e.rpath(op.Path)); err != nil {
		var ae *oneapi.Error
		if errors.As(err, &ae) && !oneapi.IsAuth(err) {
			// For example, a name clash in the old folder. Upload it instead.
			return e.upload(ctx, Op{Kind: Upload, Path: op.Path, Local: op.Local}, time.Now().Add(e.cfg.Slice))
		}
		return err
	}
	if err := e.record(ctx, op); err != nil {
		return err
	}
	return e.st.forget(op.From)
}

// record stores a finished transfer as the new common state.
func (e *Engine) record(ctx context.Context, op Op) error {
	var got oneapi.Entry
	var err error
	for try := range 5 {
		got, err = e.cfg.API.Stat(ctx, e.rpath(op.Path))
		if err == nil && got.Size == op.Local.Size {
			return e.st.put(op.Path, Base{Size: op.Local.Size, Hash: op.Local.Hash, LocalMTime: op.Local.MTime, RemoteTime: got.Time})
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(try) * 500 * time.Millisecond):
		}
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: NAS has %d bytes instead of %d", errChanged, got.Size, op.Local.Size)
}

func (e *Engine) chunkSize() int64 {
	e.chunkMu.Lock()
	defer e.chunkMu.Unlock()
	return e.chunk
}

func (e *Engine) adapt(sent int64, took time.Duration) {
	e.chunkMu.Lock()
	defer e.chunkMu.Unlock()
	if sent < e.chunk {
		return // a short last chunk says little
	}
	next := int64(float64(sent) * float64(e.cfg.ChunkTarget) / float64(max(took, time.Millisecond)))
	e.chunk = min(max(next, e.chunk/2, e.cfg.MinChunk), e.chunk*2, maxChunk)
}

func (e *Engine) upload(ctx context.Context, op Op, deadline time.Time) error {
	name := e.abs(op.Path)
	if !sameLocal(name, op.Local) {
		return errChanged
	}
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	replace := op.Remote != nil
	up, err := e.st.getUpload(op.Path)
	if err != nil {
		return err
	}
	if up.hash != op.Local.Hash || up.replace != replace || up.offset >= op.Local.Size {
		up = upload{hash: op.Local.Hash, replace: replace}
	}
	if up.offset > 0 {
		e.cfg.Logf("resuming upload of %s at %d of %d bytes", op.Path, up.offset, op.Local.Size)
	}
	size := op.Local.Size
	for {
		buf := make([]byte, min(e.chunkSize(), size-up.offset))
		if _, err := io.ReadFull(io.NewSectionReader(f, up.offset, int64(len(buf))), buf); err != nil {
			return errChanged
		}
		if !sameLocal(name, op.Local) {
			return errChanged
		}
		final := up.offset+int64(len(buf)) == size
		if final { // the file goes live with this chunk
			if err := e.sameRemote(ctx, op.Path, op.Remote); err != nil {
				return err
			}
		}
		start := time.Now()
		cctx, cancel := context.WithTimeout(ctx, e.cfg.ChunkTimeout)
		id, err := e.cfg.API.UploadChunk(cctx, oneapi.Chunk{Dir: path.Dir(e.rpath(op.Path)), Name: path.Base(op.Path),
			ID: up.id, Offset: up.offset, Total: size, Replace: replace, Data: buf})
		cancel()
		if errors.Is(err, oneapi.ErrUploadGone) {
			if derr := e.st.dropUpload(op.Path); derr != nil {
				return derr
			}
			return errChanged // starts over next time, after looking at the NAS again
		}
		if err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				e.adapt(max(int64(len(buf)), e.chunkSize()), 2*e.cfg.ChunkTarget)
			}
			return err
		}
		if final {
			break
		}
		e.adapt(int64(len(buf)), time.Since(start))
		up.id = id
		up.offset += int64(len(buf))
		e.progress(func(p *Progress) { p.Bytes += int64(len(buf)) })
		if err := e.st.putUpload(op.Path, up); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return errSlice
		}
	}
	if err := e.record(ctx, op); err != nil {
		return err
	}
	return e.st.dropUpload(op.Path)
}

func conflictName(rel string, now time.Time) string {
	ext := path.Ext(rel)
	if ext == path.Base(rel) {
		ext = "" // dotfile
	}
	return strings.TrimSuffix(rel, ext) + " (conflict " + now.Format("2006-01-02 150405") + ")" + ext
}

// setAside renames a local item to a free conflict name.
func (e *Engine) setAside(rel string) (string, error) {
	now := time.Now()
	for range 100 {
		c := conflictName(rel, now)
		if _, err := os.Lstat(e.abs(c)); errors.Is(err, fs.ErrNotExist) {
			return c, os.Rename(e.abs(rel), e.abs(c))
		}
		now = now.Add(time.Second)
	}
	return "", fmt.Errorf("%w: no free conflict name for %s", errLocal, rel)
}

type idleReader struct {
	r     io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (i *idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	i.timer.Reset(i.idle)
	return n, err
}

// fetch brings the NAS version into a temporary file, resuming if possible.
func (e *Engine) fetch(ctx context.Context, op Op, deadline time.Time) (tmp string, fresh bool, err error) {
	if err := os.MkdirAll(e.abs(tmpDir), 0o700); err != nil {
		return "", false, err
	}
	sum := sha256.Sum256([]byte(op.Path))
	tmp = filepath.Join(e.abs(tmpDir), hex.EncodeToString(sum[:16]))
	size, rtime, err := e.st.getDownload(op.Path)
	if err != nil {
		return "", false, err
	}
	flags := os.O_CREATE | os.O_WRONLY
	if size != op.Remote.Size || rtime != op.Remote.Time {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(tmp, flags, 0o600)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	if err := e.st.putDownload(op.Path, op.Remote.Size, op.Remote.Time); err != nil {
		return "", false, err
	}
	off, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return "", false, err
	}
	if off > op.Remote.Size {
		if err := f.Truncate(0); err != nil {
			return "", false, err
		}
		if off, err = f.Seek(0, io.SeekStart); err != nil {
			return "", false, err
		}
	}
	if off < op.Remote.Size {
		var vfs syscall.Statfs_t
		if err := syscall.Statfs(e.cfg.Root, &vfs); err != nil {
			return "", false, fmt.Errorf("%w: %v", errLocal, err)
		}
		if free := int64(vfs.Bavail) * int64(vfs.Bsize); free-(op.Remote.Size-off) < e.cfg.MinFree {
			return "", false, fmt.Errorf("%w: not enough free disk space", errLocal)
		}
		if off > 0 {
			e.cfg.Logf("resuming download of %s at %d of %d bytes", op.Path, off, op.Remote.Size)
		}
		dctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		timer := time.AfterFunc(e.cfg.IdleTimeout, func() { cancel(errors.New("download stalled")) })
		defer timer.Stop()
		rc, err := e.cfg.API.Open(dctx, e.rpath(op.Path), off)
		if err != nil {
			if cause := context.Cause(dctx); cause != nil {
				return "", false, cause
			}
			return "", false, err
		}
		defer rc.Close()
		// Whether the NAS says it is sending the planned version.
		fresh = off == 0 && rc.Size == op.Remote.Size && rc.Time == op.Remote.Time
		src := &idleReader{rc, timer, e.cfg.IdleTimeout}
		for off < op.Remote.Size {
			n, err := io.CopyN(f, src, min(op.Remote.Size-off, 1<<20))
			e.progress(func(p *Progress) { p.Bytes += n })
			off += n
			if off == op.Remote.Size {
				break
			}
			if err == io.EOF {
				return "", false, io.ErrUnexpectedEOF // reconnect and resume
			}
			if err != nil {
				if cause := context.Cause(dctx); cause != nil {
					return "", false, cause
				}
				return "", false, err
			}
			if time.Now().After(deadline) {
				return "", false, errSlice
			}
		}
	}
	return tmp, fresh, f.Sync()
}

// verify makes sure that a finished download is whole and of the planned
// version: if it changed on the NAS meanwhile, the pieces may not belong together.
// A small file that came in one reply is taken on that reply's word. Large files
// are checked against the NAS's SHA-1 where it has one, like Syncthing's blocks,
// and again by size and time unless one reply said both.
func (e *Engine) verify(ctx context.Context, op Op, tmp string, fresh bool) error {
	if op.Remote.Size < hashFrom || op.Remote.Size > hashUpTo {
		if fresh {
			return nil
		}
		return e.sameRemote(ctx, op.Path, op.Remote)
	}
	want, size, err := e.cfg.API.Hash(ctx, e.rpath(op.Path))
	if IsNet(err) || oneapi.IsAuth(err) {
		return err
	}
	if err != nil || want == "" || size != op.Remote.Size {
		return e.sameRemote(ctx, op.Path, op.Remote) // no checksum to go by
	}
	got, err := sumFile(ctx, tmp, sha1.New())
	if err != nil {
		return err
	}
	if got == want {
		if fresh {
			return nil
		}
		return e.sameRemote(ctx, op.Path, op.Remote)
	}
	if err := e.sameRemote(ctx, op.Path, op.Remote); err != nil {
		return err
	}
	// The NAS keeps a wrong checksum for some files that are intact (PNGs whose every
	// block checks out, for example). Two whole downloads of the unchanged file that
	// agree rule out damage on the way, so the file is taken as it is.
	seen := fmt.Sprintf("%s %d %d", got, op.Remote.Size, op.Remote.Time)
	e.failMu.Lock()
	again := e.mismatch[op.Path] == seen
	if again {
		delete(e.mismatch, op.Path)
	} else {
		e.mismatch[op.Path] = seen
	}
	e.failMu.Unlock()
	if again {
		e.cfg.Logf("%s: the NAS's checksum is wrong for this file; two downloads agree, so it is kept", op.Path)
		return nil
	}
	return errCorrupt
}

func (e *Engine) download(ctx context.Context, op Op, deadline time.Time) (conflict string, err error) {
	name := e.abs(op.Path)
	if !sameLocal(name, op.Local) {
		return "", errChanged
	}
	tmp, fresh, err := e.fetch(ctx, op, deadline)
	if err != nil {
		return "", err
	}
	discard := func() { _ = os.Remove(tmp); _ = e.st.dropDownload(op.Path) }
	if err := e.verify(ctx, op, tmp, fresh); err != nil {
		if errors.Is(err, errChanged) || errors.Is(err, errCorrupt) {
			discard()
		}
		return "", err
	}
	hash, err := hashFile(ctx, tmp)
	if err != nil {
		return "", err
	}
	if !sameLocal(name, op.Local) {
		return "", errChanged
	}
	if op.Kind == Merge && hash == op.Local.Hash {
		discard()
		return "", e.st.put(op.Path, Base{Size: op.Local.Size, Hash: hash, LocalMTime: op.Local.MTime, RemoteTime: op.Remote.Time})
	}
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		return "", err
	}
	mt := time.Unix(op.Remote.Time, 0)
	if err := os.Chtimes(tmp, mt, mt); err != nil {
		return "", err
	}
	switch {
	case op.Local == nil:
	case op.Kind == Merge:
		if conflict, err = e.setAside(op.Path); err != nil {
			return "", err
		}
		e.cfg.Logf("conflict: %s changed on both sides; the local version is now %s", op.Path, conflict)
	default: // keep the replaced version for a while
		if err := e.trash(op.Path); err != nil {
			return "", err
		}
	}
	// Link fails if the name was taken in the meantime, where rename would overwrite.
	if err := os.Link(tmp, name); err != nil {
		return conflict, err
	}
	fi, err := os.Lstat(name)
	if err != nil {
		return conflict, err
	}
	if err := e.st.put(op.Path, Base{Size: op.Remote.Size, Hash: hash, LocalMTime: fi.ModTime().UnixNano(), RemoteTime: op.Remote.Time}); err != nil {
		return conflict, err
	}
	discard()
	return conflict, nil
}

// The trash takes what the NAS has no copy of: versions replaced by a newer one from
// there, and unsynced files in a folder that goes.
const trashStamp = "2006-01-02"

func (e *Engine) trash(rel string) error {
	day := filepath.Join(e.abs(trashDir), time.Now().Format(trashStamp))
	for i := 0; ; i++ {
		dir := day
		if i > 0 { // the plain place is taken, possibly by a file where we need a folder
			dir = filepath.Join(day, fmt.Sprintf("again-%d", i))
		}
		dst := filepath.Join(dir, filepath.FromSlash(rel))
		err := os.MkdirAll(filepath.Dir(dst), 0o755)
		if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err := os.Lstat(dst); errors.Is(err, fs.ErrNotExist) {
			return os.Rename(e.abs(rel), dst)
		}
	}
}

func (e *Engine) purgeTrash() {
	days, _ := os.ReadDir(e.abs(trashDir))
	for _, d := range days {
		t, err := time.ParseInLocation(trashStamp, d.Name(), time.Local)
		if err == nil && time.Since(t) > e.cfg.TrashKeep+24*time.Hour {
			_ = os.RemoveAll(filepath.Join(e.abs(trashDir), d.Name()))
		}
	}
}

func (e *Engine) removeLocalDir(rel string) error {
	es, err := os.ReadDir(e.abs(rel))
	if err != nil {
		return err
	}
	for _, d := range es {
		if !ignored(path.Join(rel, d.Name())) {
			return errChanged // something new is in there
		}
	}
	for _, d := range es {
		if err := e.trash(path.Join(rel, d.Name())); err != nil {
			return err
		}
	}
	if err := os.Remove(e.abs(rel)); err != nil {
		return err
	}
	return e.st.forget(rel)
}
