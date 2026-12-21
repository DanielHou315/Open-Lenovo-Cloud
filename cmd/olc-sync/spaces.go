package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/DanielHou315/open-lenovo-cloud/internal/oneapi"
	"github.com/DanielHou315/open-lenovo-cloud/internal/syncer"
)

const defaultSpaces = "Personal=/"

// space is one NAS folder synced with the subfolder Name of the synced folder.
type space struct {
	Name, Remote string
	Keep         bool
	engine       *syncer.Engine // opened on first use
	wake         <-chan struct{}
}

func dbFile(data, name string) string { return filepath.Join(data, "sync."+name+".db") }

func mode(keep bool) string {
	if keep {
		return "keep"
	}
	return "two-way"
}

// parseSpaces reads OLC_SPACES: comma-separated name=NAS path[:keep] entries.
func parseSpaces(v string) ([]*space, error) {
	var out []*space
	for _, item := range strings.Split(v, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		name, remote, _ := strings.Cut(item, "=")
		remote, keep := strings.CutSuffix(remote, ":keep")
		if remote != "/" {
			remote = strings.TrimSuffix(remote, "/")
		}
		if name == "" || name[0] == '.' || strings.ContainsAny(name, `/\?#%`) {
			return nil, fmt.Errorf("OLC_SPACES: %q is not usable as a folder name", name)
		}
		if remote == "" || remote[0] == '.' || path.Clean(remote) != remote {
			return nil, fmt.Errorf("OLC_SPACES: %q must look like name=/, name=public or name=public/folder", item)
		}
		for _, o := range out {
			if strings.EqualFold(o.Name, name) {
				return nil, fmt.Errorf("OLC_SPACES: the name %q is used twice", name)
			}
			a, b := strings.TrimSuffix(remote, "/")+"/", strings.TrimSuffix(o.Remote, "/")+"/"
			if strings.HasPrefix(a, b) || strings.HasPrefix(b, a) {
				return nil, fmt.Errorf("OLC_SPACES: %s and %s overlap", o.Remote, remote)
			}
		}
		out = append(out, &space{Name: name, Remote: remote, Keep: keep})
	}
	if len(out) == 0 {
		return nil, errors.New("OLC_SPACES names nothing to sync")
	}
	return out, nil
}

// prepare creates the local folder of a space that is synced for the first time.
// Later on a missing folder means a problem, which the engine reports.
func (s *space) prepare(data, root string) error {
	if _, err := os.Stat(dbFile(data, s.Name)); !errors.Is(err, fs.ErrNotExist) {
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
	if len(es) > 0 { // these files would be uploaded, maybe to where other people see them
		return fmt.Errorf("%s already has files in it; empty it or choose another name in OLC_SPACES", dir)
	}
	return nil
}

func pauseFile(data, name string) string { return filepath.Join(data, "paused."+name) }

func paused(data, name string) bool {
	_, err := os.Stat(pauseFile(data, name))
	return err == nil
}

// known checks a space name given on the command line.
func known(data, name string) (spaceStatus, error) {
	s, err := readStatus(data)
	if err != nil {
		return spaceStatus{}, err
	}
	var names []string
	for _, sp := range s.Spaces {
		if sp.Name == name {
			return sp, nil
		}
		names = append(names, sp.Name)
	}
	return spaceStatus{}, fmt.Errorf("no space %q; there is: %s", name, strings.Join(names, ", "))
}

func setPaused(data, name string, on bool) error {
	if _, err := known(data, name); err != nil {
		return err
	}
	if on {
		if err := os.WriteFile(pauseFile(data, name), nil, 0o600); err != nil {
			return err
		}
		fmt.Printf("%s is paused, also after a restart. Continue with: olc-sync resume %s\n", name, name)
		return nil
	}
	if err := os.Remove(pauseFile(data, name)); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is not paused", name)
	} else if err != nil {
		return err
	}
	fmt.Printf("%s continues.\n", name)
	return nil
}

func fetch(data, name, rel string) error {
	if _, err := known(data, name); err != nil {
		return err
	}
	rel = strings.Trim(path.Clean("/"+rel), "/")
	n, err := syncer.Fetch(dbFile(data, name), rel)
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("no files there are kept on the NAS only")
	}
	fmt.Printf("%d files will be downloaded again.\n", n)
	return nil
}

// found is what the NAS offers, saved by the running sync for `olc-sync spaces`.
type found struct {
	Updated time.Time     `json:"updated"`
	Folders []foundFolder `json:"folders"`
}

type foundFolder struct {
	Path  string `json:"path"`
	Label string `json:"label,omitempty"`
	Top   bool   `json:"top"`
	Size  int64  `json:"size"`
	Files int    `json:"files"`
}

func foundFile(data string) string { return filepath.Join(data, "spaces.json") }

// discover looks up the spaces and the folders directly in them.
func discover(ctx context.Context, api *oneapi.Client) (found, error) {
	out := found{Updated: time.Now()}
	groups, err := api.Groups(ctx)
	if err != nil {
		return out, err
	}
	tops := []foundFolder{{Path: "/", Label: "your personal space"}, {Path: "public", Label: "the public space"}}
	for _, g := range groups {
		tops = append(tops, foundFolder{Path: g.Path, Label: "group " + g.Name})
	}
	for _, t := range tops {
		st, err := api.Stat(ctx, t.Path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return out, err
		}
		t.Top, t.Size, t.Files = true, st.Size, st.Files
		out.Folders = append(out.Folders, t)
		es, err := api.List(ctx, t.Path)
		if err != nil {
			return out, err
		}
		for _, e := range es {
			if !e.IsDir() {
				continue
			}
			p := path.Join(t.Path, e.Name)
			st, err := api.Stat(ctx, p)
			if err != nil {
				return out, err
			}
			out.Folders = append(out.Folders, foundFolder{Path: p, Size: st.Size, Files: st.Files})
		}
	}
	return out, nil
}

func showSpaces(data string) error {
	s, err := readStatus(data)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(foundFile(data))
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("the NAS has not been looked at yet; try again a minute after the sync has connected")
	}
	if err != nil {
		return err
	}
	var f found
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	fmt.Printf("On the NAS, as of %s:\n\n%10s %8s  %s\n", f.Updated.Local().Format(time.DateTime), "SIZE", "FILES", "PATH")
	for _, d := range f.Folders {
		indent, note := "  ", ""
		if d.Top {
			indent, note = "", "   ("+d.Label+")"
		}
		for _, sp := range s.Spaces {
			if sp.Remote == d.Path {
				note += "   <- synced as " + sp.Name + ", " + mode(sp.Keep)
				if paused(data, sp.Name) {
					note += ", paused"
				}
			}
		}
		fmt.Printf("%10s %8d  %s%s%s\n", size(d.Size), d.Files, indent, d.Path, note)
	}
	fmt.Println("\nChoose what to sync with OLC_SPACES, for example: OLC_SPACES=\"Me=/,Public=public\"")
	return nil
}

func size(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	}
	return fmt.Sprintf("%.1f KB", float64(n)/1e3)
}
