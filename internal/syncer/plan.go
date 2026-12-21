package syncer

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"sort"
	"strings"
)

// Local and Remote describe one path as found by a scan. Paths are relative to
// the sync root and use slashes.
type Local struct {
	Dir   bool
	Size  int64
	MTime int64  // nanoseconds
	Hash  string // always set for settled files
	Busy  bool   // still being written: leave alone for now
	Other bool   // a link or device: cannot be synced
}

type Remote struct {
	Dir  bool
	Size int64
	Time int64
	// Ignored counts entries directly inside this directory that are not synced.
	IgnoredFiles, IgnoredDirs int
}

type Kind int

const (
	Record         Kind = iota // both sides already match: just remember it
	Forget                     // gone on both sides
	Keep                       // gone here on purpose; stays on the NAS
	SetAside                   // rename the local item to a conflict name
	MkdirLocal                 //
	MkdirRemote                //
	MoveRemote                 // renamed locally: From -> Path
	Upload                     //
	Download                   //
	Merge                      // changed on both sides: same contents, or a conflict
	DeleteLocal                // for good: the NAS has it in its recycle bin
	DeleteRemote               // to the NAS recycle bin
	RemoveLocalDir             //
)

func (k Kind) String() string {
	return [...]string{"record", "forget", "keep on NAS only", "set aside", "create local folder", "create remote folder", "move on NAS",
		"upload", "download", "merge", "delete here", "delete on NAS", "remove local folder"}[k]
}

// Op is one step. Local, Remote and Base are the scanned states it relies on;
// nil means absent.
type Op struct {
	Kind   Kind
	Path   string
	From   string
	Local  *Local
	Remote *Remote
	// For DeleteRemote of a directory: what must still be inside it.
	WantFiles, WantDirs int
	// Files lists the file paths a delete covers.
	Files []string
}

func ptr[T any](m map[string]T, k string) *T {
	if v, ok := m[k]; ok {
		return &v
	}
	return nil
}

// Plan decides how to bring both sides together. It does no I/O. With keep, what is
// deleted or moved away here stays on the NAS and is not downloaded again.
func Plan(local map[string]Local, remote map[string]Remote, base map[string]Base, keep bool) []Op {
	set := map[string]bool{}
	for p := range local {
		set[p] = true
	}
	for p := range remote {
		set[p] = true
	}
	for p := range base {
		set[p] = true
	}
	paths := make([]string, 0, len(set))
	for p := range set {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var ops []Op
	held := map[string]bool{} // subtrees to leave for the next run
	isHeld := func(p string) bool {
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			if held[d] {
				return true
			}
		}
		return false
	}
	delLocal, delRemote := map[string]bool{}, map[string]bool{}
	stays := map[string]bool{} // on the NAS only, and meant to be
	goneHere := func(p string) {
		if keep || base[p].Kept {
			stays[p] = true
		} else {
			delRemote[p] = true
		}
	}
	var uploads []Op

	for _, p := range paths {
		l, r, b := ptr(local, p), ptr(remote, p), ptr(base, p)
		if isHeld(p) || (l != nil && (l.Busy || l.Other)) {
			continue
		}
		op := Op{Path: p, Local: l, Remote: r}
		add := func(k Kind) { op.Kind = k; ops = append(ops, op) }
		switch {
		case l == nil && r == nil:
			add(Forget)
		case l != nil && r != nil && l.Dir != r.Dir:
			held[p] = true
			add(SetAside)
		case (l != nil && l.Dir) || (r != nil && r.Dir):
			known := b != nil && b.Dir && !(b.Kept && l != nil) // put back here: like new
			switch {
			case l != nil && r != nil:
				if !known {
					add(Record)
				}
			case l != nil && known:
				delLocal[p] = true
			case l != nil:
				add(MkdirRemote)
			case known:
				goneHere(p)
			default:
				add(MkdirLocal)
			}
		default:
			known := b != nil && !b.Dir
			putBack := known && b.Kept && l != nil
			lChanged := l != nil && (putBack || !(known && l.Hash == b.Hash))
			rChanged := r != nil && !(known && r.Size == b.Size && r.Time == b.RemoteTime)
			switch {
			case l != nil && r != nil:
				switch {
				case putBack && !rChanged && l.Hash == b.Hash:
					add(Record)
				case lChanged && rChanged:
					add(Merge)
				case lChanged:
					uploads = append(uploads, op)
				case rChanged:
					add(Download)
				case l.MTime != b.LocalMTime:
					add(Record)
				}
			case l != nil && known && !lChanged:
				delLocal[p] = true
			case l != nil: // new here, or edited here and deleted there: the edit wins
				uploads = append(uploads, op)
			case known && !rChanged:
				goneHere(p)
			default:
				add(Download)
			}
		}
	}

	// A file that vanished here while an identical one appeared was renamed.
	// Moving it on the NAS avoids sending it again.
	gone := map[string][]string{}
	for _, set := range []map[string]bool{delRemote, stays} {
		for p := range set {
			if b := base[p]; !b.Dir && !b.Kept && b.Size > 0 {
				gone[b.Hash] = append(gone[b.Hash], p)
			}
		}
	}
	for _, g := range gone {
		sort.Strings(g)
	}
	for _, up := range uploads {
		up.Kind = Upload
		if g := gone[up.Local.Hash]; up.Remote == nil && len(g) > 0 {
			from := g[0]
			gone[up.Local.Hash] = g[1:]
			delete(delRemote, from)
			delete(stays, from)
			ops = append(ops, Op{Kind: MoveRemote, Path: up.Path, From: from, Local: up.Local, Remote: ptr(remote, from)})
			continue
		}
		ops = append(ops, up)
	}

	// A directory goes only if everything in it goes. Walk children before parents.
	moved := map[string]bool{}
	for _, op := range ops {
		if op.Kind == MoveRemote {
			moved[op.From] = true
		}
	}
	keepLocal, keepRemote := map[string]bool{}, map[string]bool{}
	needLocal := map[string]bool{} // holds something on the NAS that belongs here too
	movedFrom := map[string]bool{} // something in it was renamed to elsewhere
	for i := len(paths) - 1; i >= 0; i-- {
		p := paths[i]
		l, r := ptr(local, p), ptr(remote, p)
		if delLocal[p] && l.Dir && keepLocal[p] {
			delete(delLocal, p)
			ops = append(ops, Op{Kind: MkdirRemote, Path: p, Local: l})
		}
		if delRemote[p] && r.Dir && keepRemote[p] {
			delete(delRemote, p)
			if needLocal[p] {
				ops = append(ops, Op{Kind: MkdirLocal, Path: p, Remote: r})
			} else {
				stays[p] = true
			}
		}
		if stays[p] && r.Dir && movedFrom[p] && !keepRemote[p] {
			delete(stays, p) // the empty shell of a renamed folder
			delRemote[p] = true
		}
		if moved[p] || (delRemote[p] && movedFrom[p]) {
			movedFrom[path.Dir(p)] = true
		}
		if l != nil && !delLocal[p] {
			keepLocal[path.Dir(p)] = true
		}
		if r != nil && !delRemote[p] && !moved[p] {
			keepRemote[path.Dir(p)] = true
			if !stays[p] || needLocal[p] {
				needLocal[path.Dir(p)] = true
			}
		}
	}

	for _, p := range paths {
		if stays[p] && !base[p].Kept && !needLocal[p] {
			ops = append(ops, Op{Kind: Keep, Path: p, Remote: ptr(remote, p)})
		}
		if delLocal[p] {
			l := local[p]
			if l.Dir {
				ops = append(ops, Op{Kind: RemoveLocalDir, Path: p, Local: &l})
			} else {
				ops = append(ops, Op{Kind: DeleteLocal, Path: p, Local: &l, Files: []string{p}})
			}
		}
	}
	// On the NAS, recycle a whole directory in one step.
	top := map[string]*Op{}
	var tops []string
	for _, p := range paths {
		if !delRemote[p] {
			continue
		}
		r := remote[p]
		root := p
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			if delRemote[d] {
				root = d
			}
		}
		if root == p {
			top[p] = &Op{Kind: DeleteRemote, Path: p, Remote: &r}
			tops = append(tops, p)
		}
		t := top[root]
		switch {
		case !r.Dir:
			t.Files = append(t.Files, p)
			t.WantFiles++
		case root != p:
			t.WantDirs++
		}
		t.WantFiles += r.IgnoredFiles
		t.WantDirs += r.IgnoredDirs
	}
	for _, p := range tops {
		ops = append(ops, *top[p])
	}
	sort.SliceStable(ops, func(i, j int) bool { return ops[i].Kind < ops[j].Kind })
	return ops
}

// manyFiles is how many deletions always need approval, however large the space.
const manyFiles = 500

func isDelete(k Kind) bool { return k == DeleteLocal || k == DeleteRemote || k == RemoveLocalDir }

// MassDeletion returns the files that would be deleted, and an ID for exactly that
// set, when a plan deletes everything, more than half of what is tracked, or very
// many files. That is what a detached disk or a slip of the hand looks like.
func MassDeletion(ops []Op, base map[string]Base) (files []string, id string) {
	tracked := 0
	for _, b := range base {
		if !b.Dir && !b.Kept {
			tracked++
		}
	}
	h := sha256.New()
	for _, op := range ops {
		for _, f := range op.Files {
			files = append(files, f)
			h.Write([]byte(op.Kind.String() + "\x00" + f + "\x00"))
		}
	}
	n := len(files)
	if (n >= 2 && n == tracked) || (n >= 5 && 2*n > tracked) || n >= manyFiles {
		return files, hex.EncodeToString(h.Sum(nil))[:12]
	}
	return nil, ""
}

// ignored names are never synced, in either direction. A marker deeper down is left
// from when that folder was synced on its own.
func ignored(rel string) bool {
	n := path.Base(rel)
	if n == markerName || (path.Dir(rel) == "." && (n == tmpDir || n == trashDir)) {
		return true
	}
	switch n {
	case ".DS_Store", "Thumbs.db", "desktop.ini":
		return true
	}
	return strings.HasPrefix(n, "~$") || strings.HasPrefix(n, ".~lock.")
}
