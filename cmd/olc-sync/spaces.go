package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/DanielHou315/open-lenovo-cloud/internal/syncer"
)

// space is one NAS folder synced with one local folder. Name is empty for the
// personal space, which fills the synced folder itself; others get a subfolder.
type space struct {
	Name, Remote string
	engine       *syncer.Engine
	wake         <-chan struct{}
}

func (s *space) dbFile(data string) string {
	if s.Name == "" {
		return filepath.Join(data, "sync.db")
	}
	return filepath.Join(data, "sync."+s.Name+".db")
}

// parseSpaces reads OLC_SPACES, like "public=public,Films=public/films". The
// personal space always comes first.
func parseSpaces(v string) ([]*space, error) {
	out := []*space{{Remote: "/"}}
	for _, item := range strings.Split(v, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		name, remote, _ := strings.Cut(item, "=")
		remote = strings.TrimSuffix(remote, "/")
		if name == "" || name[0] == '.' || strings.ContainsAny(name, `/\?#%`) {
			return nil, fmt.Errorf("OLC_SPACES: %q is not usable as a folder name", name)
		}
		if remote == "" || remote[0] == '/' || remote[0] == '.' || path.Clean(remote) != remote {
			return nil, fmt.Errorf("OLC_SPACES: %q must look like name=public or name=public/folder", item)
		}
		for _, o := range out[1:] {
			if strings.EqualFold(o.Name, name) {
				return nil, fmt.Errorf("OLC_SPACES: the name %q is used twice", name)
			}
			if strings.HasPrefix(remote+"/", o.Remote+"/") || strings.HasPrefix(o.Remote+"/", remote+"/") {
				return nil, fmt.Errorf("OLC_SPACES: %s and %s overlap", o.Remote, remote)
			}
		}
		out = append(out, &space{Name: name, Remote: remote})
	}
	return out, nil
}

// prepare creates the local folder of a space that is synced for the first time.
// Later on a missing folder means a problem, which the engine reports.
func (s *space) prepare(data, root string) error {
	if s.Name == "" {
		return nil
	}
	if _, err := os.Stat(s.dbFile(data)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dir := filepath.Join(root, s.Name)
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	es, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(es) > 0 { // these files would be uploaded to where other people see them
		return fmt.Errorf("%s already has files in it; empty it or choose another name in OLC_SPACES", dir)
	}
	return nil
}
