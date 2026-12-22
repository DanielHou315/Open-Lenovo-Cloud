package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestConfigFile(t *testing.T) {
	spaces, err := parseConfig("# comment\n Me = / \nPublic=public/  # the public space\n\n电影 = group/1_a/电影 keep\n")
	if err != nil {
		t.Fatal(err)
	}
	again, err := parseConfig(formatConfig(spaces))
	if err != nil || len(again) != 3 || *again[0] != (space{Name: "Me", Remote: "/"}) ||
		*again[1] != (space{Name: "Public", Remote: "public"}) || *again[2] != (space{Name: "电影", Remote: "group/1_a/电影", Keep: true}) {
		t.Fatalf("%v %+v", err, again)
	}
	for _, bad := range []string{"", "# only a comment", "public", "a = public kept", "a = public keep x", "a b = public",
		"a = /\nb = /docs", "a = public\nA = group/1", "= public", "a = ../x"} {
		if _, err := parseConfig(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestConfigFirstStartAndCommands(t *testing.T) {
	dir, data := t.TempDir(), t.TempDir()
	t.Setenv("OLC_CONFIG_DIR", dir)
	t.Setenv("OLC_SPACES", "Daniel=/,Public=public")
	if err := addSpace(data, "Films", "public/films", false); err == nil {
		t.Fatal("added to a file that does not exist")
	}
	spaces, loaded, err := loadConfig() // the first start takes over OLC_SPACES
	if err != nil || len(spaces) != 2 || spaces[1].Remote != "public" {
		t.Fatalf("%v %+v", err, spaces)
	}
	t.Setenv("OLC_SPACES", "Other=/")
	if spaces, _, _ := loadConfig(); len(spaces) != 2 {
		t.Fatal("OLC_SPACES still read after the first start")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	problems := make(chan string, 10)
	changed := make(chan bool, 1)
	go func() {
		changed <- configChanged(ctx, loaded, time.Millisecond, func(err error) {
			if err != nil {
				problems <- err.Error()
			}
		})
	}()
	// Written in one step, as the watcher polls fast enough here to see a half-written file twice.
	if err := writeFile(configFile(), []byte("broken")); err != nil { // a bad hand edit
		t.Fatal(err)
	}
	select {
	case p := <-problems:
		if !strings.Contains(p, "line 1") {
			t.Fatalf("bad edit reported as %q", p)
		}
	case <-ctx.Done():
		t.Fatal("bad edit not reported")
	}
	if err := addSpace(data, "Films", "public/films", true); err == nil {
		t.Fatal("edited a file that does not parse")
	}
	if err := writeFile(configFile(), loaded); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, remote string
		ok           bool
	}{{"Films", "group/1_a/films", true}, {"films", "group/2", false}, {"Inside", "public/x", false}, {"a/b", "group/3", false}} {
		if err := addSpace(data, c.name, c.remote, true); (err == nil) != c.ok {
			t.Fatalf("add %s %s: %v", c.name, c.remote, err)
		}
	}
	if !<-changed {
		t.Fatal("change not noticed")
	}
	if len(problems) > 0 {
		t.Fatalf("also reported: %q", <-problems)
	}
	b, _ := os.ReadFile(configFile())
	if !strings.Contains(string(b), "Films = group/1_a/films keep\n") || !strings.HasPrefix(string(b), "# The spaces") {
		t.Fatalf("file:\n%s", b)
	}

	if err := removeSpace(data, "Nope"); err == nil {
		t.Fatal("removed a space that does not exist")
	}
	for _, name := range []string{"Films", "Public"} {
		if err := removeSpace(data, name); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeSpace(data, "Daniel"); err == nil {
		t.Fatal("removed the last space")
	}
	if spaces, _, err := loadConfig(); err != nil || len(spaces) != 1 || spaces[0].Name != "Daniel" {
		t.Fatalf("%v %+v", err, spaces)
	}
}

func TestConfigProblemNeedsAttention(t *testing.T) {
	data := t.TempDir()
	d := &daemon{data: data, st: status{State: "connected", Spaces: []spaceStatus{{Name: "Me", LastSync: time.Now()}}}}
	d.configProblem(nil)
	if err := showStatus(data, true); err != nil {
		t.Fatal(err)
	}
	d.configProblem(os.ErrInvalid)
	if err := showStatus(data, true); err == nil {
		t.Fatal("a broken spaces file went unreported")
	}
}
