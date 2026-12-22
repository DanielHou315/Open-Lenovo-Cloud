package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The spaces to sync live in a small text file, so that they can be changed with
// `olc-sync add` and `remove`, or by hand, while the sync runs.
const configHeader = `# The spaces that olc-sync keeps in sync, one per line:
#   name = NAS path          two-way
#   name = NAS path keep     files deleted or moved away here stay on the NAS
# NAS paths: / (personal), public, public/<folder>, group/<id>; see "olc-sync spaces".
# Change this with "olc-sync add" and "olc-sync remove", or edit it: the running
# sync picks up changes within seconds.
`

func defaultConfigDir() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(d) {
		return filepath.Join(d, "open-lenovo-cloud")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "open-lenovo-cloud")
}

func configFile() string {
	return filepath.Join(env("OLC_CONFIG_DIR", defaultConfigDir()), "spaces.conf")
}

// parseConfig reads the spaces file.
func parseConfig(text string) ([]*space, error) {
	var out []*space
	for i, line := range strings.Split(text, "\n") {
		line, _, _ = strings.Cut(line, "#")
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		name, rest, ok := strings.Cut(line, "=")
		f := strings.Fields(rest)
		if !ok || len(f) == 0 || len(f) > 2 || (len(f) == 2 && f[1] != "keep") {
			return nil, fmt.Errorf("line %d: %q should look like: name = NAS path, or name = NAS path keep", i+1, line)
		}
		s := &space{Name: strings.TrimSpace(name), Remote: f[0], Keep: len(f) == 2}
		if err := addTo(&out, s); err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("it names nothing to sync")
	}
	return out, nil
}

// formatConfig writes spaces in the file's format.
func formatConfig(spaces []*space) string {
	var b strings.Builder
	b.WriteString(configHeader)
	for _, s := range spaces {
		fmt.Fprintf(&b, "%s = %s", s.Name, s.Remote)
		if s.Keep {
			b.WriteString(" keep")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// loadConfig reads the spaces file. The first time, it is made from OLC_SPACES,
// which older versions read, or holds the personal space.
func loadConfig() ([]*space, []byte, error) {
	file := configFile()
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		from := env("OLC_SPACES", defaultSpaces)
		spaces, err := parseSpaces(from)
		if err != nil {
			return nil, nil, err
		}
		b = []byte(formatConfig(spaces))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return nil, nil, err
		}
		if err := writeFile(file, b); err != nil {
			return nil, nil, err
		}
		log.Printf("wrote %s with %s", file, from)
		return spaces, b, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if os.Getenv("OLC_SPACES") != "" {
		log.Printf("OLC_SPACES is no longer read; the spaces are in %s", file)
	}
	spaces, err := parseConfig(string(b))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", file, err)
	}
	return spaces, b, nil
}

// writeFile replaces a file at once, so that a reader never sees half of it.
func writeFile(name string, b []byte) error {
	tmp := name + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, name)
}

// configChanged returns when the spaces file holds other valid spaces than was
// loaded, or the context ends. A file that does not parse is reported and waited
// out. Only a file that reads the same twice counts, so a half-written one does not.
func configChanged(ctx context.Context, loaded []byte, every time.Duration, bad func(error)) bool {
	tick := time.NewTicker(every)
	defer tick.Stop()
	var prev []byte
	var last error
	for {
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
		b, err := os.ReadFile(configFile())
		if err == nil && !bytes.Equal(b, prev) {
			prev = b // check again next time
			continue
		}
		if err == nil && bytes.Equal(b, loaded) {
			if last != nil {
				bad(nil)
				last = nil
			}
			continue
		}
		if err == nil {
			if _, err = parseConfig(string(b)); err == nil {
				return true
			}
			err = fmt.Errorf("%s: %w", configFile(), err)
		}
		if last == nil || err.Error() != last.Error() {
			bad(err)
			last = err
		}
	}
}

// editConfig changes the spaces file.
func editConfig(change func([]*space) ([]*space, error)) error {
	file := configFile()
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s does not exist yet; it is made when the sync first starts", file)
	}
	if err != nil {
		return err
	}
	spaces, err := parseConfig(string(b))
	if err != nil {
		return fmt.Errorf("%s: %w; fix it by hand first", file, err)
	}
	if spaces, err = change(spaces); err != nil {
		return err
	}
	return writeFile(file, []byte(formatConfig(spaces)))
}

func addSpace(data, name, remote string, keep bool) error {
	s := &space{Name: name, Remote: remote, Keep: keep}
	err := editConfig(func(spaces []*space) ([]*space, error) {
		return spaces, addTo(&spaces, s)
	})
	if err != nil {
		return err
	}
	fmt.Printf("Added %s: %s (%s), synced to the subfolder %s.\n", s.Name, s.Remote, mode(keep), s.Name)
	if f, err := readFound(data); err == nil && !f.has(s.Remote) {
		fmt.Printf("Note: %s is not among the folders that \"olc-sync spaces\" lists; if it does not exist, the space stops with a problem.\n", s.Remote)
	}
	fmt.Println("The running sync starts it within seconds. Check with: olc-sync status")
	return nil
}

func removeSpace(data, name string) error {
	err := editConfig(func(spaces []*space) ([]*space, error) {
		for i, s := range spaces {
			if s.Name == name {
				if len(spaces) == 1 {
					return nil, errors.New("it is the only space; add another first")
				}
				return append(spaces[:i], spaces[i+1:]...), nil
			}
		}
		return nil, fmt.Errorf("no space %q in %s", name, configFile())
	})
	if err != nil {
		return err
	}
	fmt.Printf("Removed %s. Its local files stay, and nothing on the NAS changes.\n", name)
	fmt.Printf("Adding it back later with the same name continues where it stopped, and catches up on deletions made meanwhile.\n")
	return nil
}
