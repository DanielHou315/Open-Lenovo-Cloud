// Package oneapi is a client for the NAS's /oneapi file API.
//
// Behaviours of the device this package works around (all seen on a live NAS):
//   - Listing a missing directory succeeds with zero entries.
//   - The older /oneapi/file/upload stores every chunk as its own file; only the
//     v1 endpoint can resume.
//   - Uploads without "overwrite" and moves pick a new name (a_1.txt) on collision.
//   - Moves are asynchronous.
//   - "public" is a folder outside the personal space "/", as are "group/<id>".
//     Its attributes exist only under "public/", with the slash.
//   - Checksums sent with an upload are ignored.
//   - "list" takes several folders at once and pages through them together; only
//     each entry's "path" says which folder it is in ("dir" is often empty).
//   - The public space has a file index ("listdb"). Creating, replacing or deleting a
//     file there changes its total or newest row; a rename changes neither.
//   - "v1/file info" gives a file's SHA-1, filled in some time after it arrives. Its
//     times are the index's and often differ from the listing's.
//     Above 10 MiB it is not the content's SHA-1 (all 950 such files checked in one
//     public space; uploading the same bytes again gives the same value), and it
//     matches no other common hash of the content either. Up to 10 MiB it is right.
//   - A download's Last-Modified is the listing's time.
package oneapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	codeInvalidSession = -40001
	codeNotFound       = -40004
	codeExists         = -40005
	codeBadUploadID    = -42010

	pageSize = 500
)

// Error is a failure reported by the NAS. Code is negative for API errors and an
// HTTP status otherwise.
type Error struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
}

func (e *Error) Error() string { return fmt.Sprintf("nas error %d: %s", e.Code, e.Msg) }

func (e *Error) Is(target error) bool {
	return (target == fs.ErrNotExist && e.Code == codeNotFound) ||
		(target == fs.ErrExist && e.Code == codeExists)
}

// IsAuth reports whether the NAS refused the session or token.
func IsAuth(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == codeInvalidSession
}

// Entry is a file or directory.
type Entry struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Size int64  `json:"size"` // of a directory: recursive in Stat, meaningless in List
	Time int64  `json:"time"` // modification time, whole seconds
	Path string `json:"path"` // full path; folders end in a slash

	// Recursive counts, set by Stat on directories only.
	Files int `json:"files"`
	Dirs  int `json:"dirs"`
}

func (e Entry) IsDir() bool { return e.Type == "dir" }

// Client talks to one NAS as one user.
type Client struct {
	Base    string // e.g. http://25.1.2.3
	HTTP    *http.Client
	Timeout time.Duration // for API calls, default 30s; UploadChunk and Open rely on ctx instead
	// Token returns the Lenovo access token. rejected is true when the NAS has just
	// refused the previous one, so a new one is needed.
	Token func(ctx context.Context, rejected bool) (string, error)

	mu      sync.Mutex
	session string
}

func (c *Client) login(ctx context.Context, stale string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != "" && c.session != stale {
		return c.session, nil
	}
	var out struct {
		Session string `json:"session"`
	}
	for _, rejected := range []bool{false, true} {
		tok, err := c.Token(ctx, rejected)
		if err != nil {
			return "", err
		}
		err = c.post(ctx, "user", map[string]any{"method": "access", "params": map[string]any{"token": tok}}, &out)
		if err == nil {
			break
		}
		if !IsAuth(err) || rejected {
			return "", fmt.Errorf("nas login: %w", err)
		}
	}
	if out.Session == "" {
		return "", errors.New("nas login: no session returned")
	}
	c.session = out.Session
	return c.session, nil
}

// withSession runs fn, logging in again once if the NAS rejects the session.
func (c *Client) withSession(ctx context.Context, fn func(session string) error) error {
	s, err := c.login(ctx, "")
	if err != nil {
		return err
	}
	err = fn(s)
	if IsAuth(err) {
		if s, err = c.login(ctx, s); err != nil {
			return err
		}
		err = fn(s)
	}
	return err
}

func decode(resp *http.Response, out any) error {
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	var env struct {
		Result bool            `json:"result"`
		Data   json.RawMessage `json:"data"`
		Error  *Error          `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return &Error{resp.StatusCode, "unexpected reply"}
	}
	if !env.Result {
		if env.Error != nil {
			return env.Error
		}
		return &Error{resp.StatusCode, "request refused"}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(env.Data, out)
}

func (c *Client) post(ctx context.Context, module string, body, out any) error {
	limit := c.Timeout
	if limit == 0 {
		limit = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+"/oneapi/"+module, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	return decode(resp, out)
}

func (c *Client) file(ctx context.Context, method string, params map[string]any, out any) error {
	return c.call(ctx, "file", method, params, out)
}

func (c *Client) call(ctx context.Context, module, method string, params map[string]any, out any) error {
	return c.withSession(ctx, func(s string) error {
		return c.post(ctx, module, map[string]any{"method": method, "session": s, "params": params}, out)
	})
}

// Group is a space shared by some of the NAS's users.
type Group struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

func (c *Client) Groups(ctx context.Context) ([]Group, error) {
	var out []Group
	err := c.call(ctx, "v1/user", "group_space", map[string]any{"cmd": "list"}, &out)
	return out, err
}

// Stat describes one path. It is the only reliable existence check.
func (c *Client) Stat(ctx context.Context, p string) (Entry, error) {
	if !strings.Contains(p, "/") {
		p += "/"
	}
	var e Entry
	err := c.file(ctx, "manage", map[string]any{"cmd": "attributes", "path": p}, &e)
	return e, err
}

// List returns a directory's entries. The caller must know the directory exists.
func (c *Client) List(ctx context.Context, dir string) ([]Entry, error) {
	var all []Entry
	seen := map[string]bool{}
	for page := 0; ; page++ {
		var out struct {
			Total int     `json:"total"`
			Pages int     `json:"pages"`
			Files []Entry `json:"files"`
		}
		err := c.file(ctx, "list", map[string]any{"path": dir, "page": page, "num": pageSize,
			"show_hidden": 1, "order": "name_asc", "ftype": "all"}, &out)
		if err != nil {
			return nil, err
		}
		for _, e := range out.Files {
			if !seen[e.Name] {
				seen[e.Name] = true
				all = append(all, e)
			}
		}
		if page+1 >= out.Pages || len(out.Files) == 0 {
			if len(all) != out.Total { // changed while we were paging
				return nil, fmt.Errorf("nas: listing of %s is incomplete (%d of %d)", dir, len(all), out.Total)
			}
			return all, nil
		}
	}
}

// ListMany lists several folders in one request, which is much faster than one
// at a time when they are small. The result maps each of dirs to its entries; a
// folder that is missing or empty has none, as with List.
func (c *Client) ListMany(ctx context.Context, dirs []string) (map[string][]Entry, error) {
	ask := make([]string, len(dirs))
	of := map[string]string{} // folder as the NAS writes it -> as asked
	for i, d := range dirs {
		k := strings.TrimSuffix(d, "/")
		if k == "" {
			k = "/"
		}
		of[k] = d
		ask[i] = strings.TrimSuffix(k, "/") + "/"
	}
	out := map[string][]Entry{}
	seen := map[string]bool{}
	for page := 0; ; page++ {
		var res struct {
			Total int     `json:"total"`
			Pages int     `json:"pages"`
			Files []Entry `json:"files"`
		}
		err := c.file(ctx, "list", map[string]any{"path": ask, "page": page, "num": pageSize,
			"show_hidden": 1, "order": "name_asc", "ftype": "all"}, &res)
		if err != nil {
			return nil, err
		}
		for _, e := range res.Files {
			p := strings.TrimSuffix(e.Path, "/")
			if seen[p] {
				continue
			}
			seen[p] = true
			d, ok := of[path.Dir(p)]
			if !ok || path.Base(p) != e.Name {
				return nil, fmt.Errorf("nas: unexpected entry %q when listing %d folders", e.Path, len(dirs))
			}
			out[d] = append(out[d], e)
		}
		if page+1 >= res.Pages || len(res.Files) == 0 {
			if len(seen) != res.Total { // changed while we were paging
				return nil, fmt.Errorf("nas: listing of %d folders is incomplete (%d of %d)", len(dirs), len(seen), res.Total)
			}
			return out, nil
		}
	}
}

// IndexMark sums up the NAS's file index of the public space in a few seconds. It
// changes when a file there is created, replaced or deleted. A rename or move
// updates the entry's path but not its ID or time, so the mark stays the same.
// A mkdir that makes missing parents as well indexes only the topmost new folder:
// the others, and everything later put in them, never show in the index.
// Other spaces have no such index.
func (c *Client) IndexMark(ctx context.Context) (string, error) {
	var out struct {
		Total int `json:"total"`
		Files []struct {
			ID int64 `json:"id"`
		} `json:"files"`
	}
	err := c.file(ctx, "listdb", map[string]any{"path": "public/", "page": 0, "num": 1,
		"ftype": "all", "order": "time_desc", "show_hidden": 1}, &out)
	if err != nil {
		return "", err
	}
	if len(out.Files) == 0 {
		return fmt.Sprint(out.Total), nil
	}
	return fmt.Sprintf("%d/%d", out.Total, out.Files[0].ID), nil
}

// Hash returns the NAS's SHA-1 of a file, as hex, with the size it belongs to. The
// NAS works it out some time after a file arrives; until then it is "".
func (c *Client) Hash(ctx context.Context, p string) (string, int64, error) {
	var out []struct {
		Hash string `json:"hash"`
		Size int64  `json:"size"`
	}
	if err := c.call(ctx, "v1/file", "info", map[string]any{"path": p}, &out); err != nil {
		return "", 0, err
	}
	if len(out) != 1 || !strings.HasPrefix(out[0].Hash, "v1-") {
		return "", 0, nil
	}
	return strings.TrimPrefix(out[0].Hash, "v1-"), out[0].Size, nil
}

func (c *Client) Mkdir(ctx context.Context, p string) error {
	return c.file(ctx, "manage", map[string]any{"cmd": "mkdir", "path": p}, nil)
}

// rename changes the name within the same directory. It fails if newName exists.
func (c *Client) rename(ctx context.Context, p, newName string) error {
	return c.file(ctx, "manage", map[string]any{"cmd": "rename", "path": p, "newname": newName}, nil)
}

// Recycle moves p to the NAS recycle bin.
func (c *Client) Recycle(ctx context.Context, p string) error {
	return c.file(ctx, "manage", map[string]any{"cmd": "delete", "path": []string{p}}, nil)
}

// Move gives the file p the path dst. dst must be free: on a collision the NAS
// would pick another name by itself. A failure can leave the file under an
// intermediate name, but never loses it.
func (c *Client) Move(ctx context.Context, p, dst string) error {
	if path.Base(p) != path.Base(dst) {
		if err := c.rename(ctx, p, path.Base(dst)); err != nil {
			return err
		}
		p = path.Join(path.Dir(p), path.Base(dst))
	}
	if p == dst {
		return nil
	}
	if err := c.file(ctx, "manage", map[string]any{"cmd": "move", "path": []string{p}, "todir": path.Dir(dst)}, nil); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for delay := 100 * time.Millisecond; ; delay = min(2*delay, 5*time.Second) {
		if _, err := c.Stat(ctx, dst); err == nil {
			if _, err := c.Stat(ctx, p); errors.Is(err, fs.ErrNotExist) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("move to %s did not finish: %w", dst, ctx.Err())
		case <-time.After(delay):
		}
	}
}

// Chunk is one piece of a resumable upload.
type Chunk struct {
	Dir, Name string
	ID        string // empty for the first chunk; the NAS assigns it
	Offset    int64
	Total     int64 // size of the whole file
	Replace   bool  // replace an existing file; otherwise the NAS picks a free name
	Data      []byte
}

// ErrUploadGone means the NAS no longer knows the upload ID.
var ErrUploadGone = errors.New("upload expired on the NAS")

// UploadChunk sends one chunk and returns the upload ID. The file appears under
// its final name only once the last chunk is in.
//
// Resending a chunk is safe except at offset 0, which the NAS counts twice: if the
// first chunk's outcome is unknown, start over without an ID. The reply's "len" is
// unreliable for the same reason, so callers must track offsets themselves.
func (c *Client) UploadChunk(ctx context.Context, ch Chunk) (string, error) {
	if (ch.ID == "") != (ch.Offset == 0) {
		return "", errors.New("oneapi: only the first chunk goes without an upload ID")
	}
	var out struct {
		ID string `json:"pid"`
	}
	overwrite := "0"
	if ch.Replace {
		overwrite = "1"
	}
	err := c.withSession(ctx, func(s string) error {
		var b bytes.Buffer
		mw := multipart.NewWriter(&b)
		for _, kv := range [][2]string{{"session", s}, {"pid", ch.ID}, {"offset", strconv.FormatInt(ch.Offset, 10)},
			{"name", ch.Name}, {"todir", ch.Dir}, {"size", strconv.FormatInt(ch.Total, 10)},
			{"overwrite", overwrite}, {"md5", ""}, {"cttime", "0"}} {
			_ = mw.WriteField(kv[0], kv[1]) // a bytes.Buffer cannot fail
		}
		w, _ := mw.CreateFormFile("file", "blob")
		_, _ = w.Write(ch.Data)
		_ = mw.Close()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+"/oneapi/v1/file/upload", &b)
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return err
		}
		return decode(resp, &out)
	})
	var ae *Error
	if errors.As(err, &ae) && ae.Code == codeBadUploadID {
		return "", ErrUploadGone
	}
	if err == nil && out.ID == "" {
		err = &Error{0, "no upload ID returned"}
	}
	return out.ID, err
}

// Open streams a file from offset. The caller must bound ctx: a dead link does not
// report itself.
// A Download is a file's contents from some offset on, with what the NAS said
// about the file when it began.
type Download struct {
	io.ReadCloser
	Size int64 // of the whole file; -1 if the NAS did not say
	Time int64 // modification time, whole seconds; 0 if the NAS did not say
}

func (c *Client) Open(ctx context.Context, p string, offset int64) (*Download, error) {
	var rc *Download
	err := c.withSession(ctx, func(s string) error {
		q := url.Values{"path": {p}, "session": {s}, "action": {"download"}, "client": {"ios"}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/oneapi/file/download?"+q.Encode(), nil)
		if err != nil {
			return err
		}
		want := http.StatusOK
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
			want = http.StatusPartialContent
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			var ue *url.Error
			if errors.As(err, &ue) { // its text contains the session
				err = ue.Err
			}
			return err
		}
		if resp.StatusCode == want {
			rc = &Download{ReadCloser: resp.Body, Size: -1}
			if want == http.StatusOK {
				rc.Size = resp.ContentLength
			} else if _, total, ok := strings.Cut(resp.Header.Get("Content-Range"), "/"); ok {
				if n, err := strconv.ParseInt(total, 10, 64); err == nil {
					rc.Size = n
				}
			}
			if t, err := http.ParseTime(resp.Header.Get("Last-Modified")); err == nil {
				rc.Time = t.Unix()
			}
			return nil
		}
		if resp.StatusCode == http.StatusNotFound {
			resp.Body.Close()
			return fs.ErrNotExist
		}
		if err := decode(resp, nil); err != nil {
			return err
		}
		return &Error{resp.StatusCode, "unexpected download reply"}
	})
	return rc, err
}
