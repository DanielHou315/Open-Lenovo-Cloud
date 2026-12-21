package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DanielHou315/open-lenovo-cloud/internal/syncer"
)

func TestParseSpaces(t *testing.T) {
	got, err := parseSpaces(" Me=/ ,Public=public/, 电影=group/1_a/电影:keep ,")
	want := []space{{Name: "Me", Remote: "/"}, {Name: "Public", Remote: "public"}, {Name: "电影", Remote: "group/1_a/电影", Keep: true}}
	if err != nil || len(got) != len(want) {
		t.Fatalf("%+v, %v", got, err)
	}
	for i := range want {
		if *got[i] != want[i] {
			t.Errorf("got %+v, want %+v", *got[i], want[i])
		}
	}
	for _, bad := range []string{"", ",", "public", "=public", "a/b=public", ".x=public", "a=:keep", "a=../x", "a=public/../x",
		"a=/,b=/docs", "a=public,b=public/x", "a=public/x,b=public", "a=public,A=group/1"} {
		if _, err := parseSpaces(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, good := range []string{defaultSpaces, "a=public/x,b=public/xy", "a=/docs,b=/pics", "a=/public,b=public"} {
		if _, err := parseSpaces(good); err != nil {
			t.Error(err)
		}
	}
}

func TestPrepareNeverSharesExistingFiles(t *testing.T) {
	data, root := t.TempDir(), t.TempDir()
	s := &space{Name: "public", Remote: "public"}
	if err := s.prepare(data, root); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(root, "public", "private.txt")
	if err := os.WriteFile(f, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.prepare(data, root); err == nil {
		t.Fatal("would upload existing files to a shared space")
	}
	if err := os.WriteFile(dbFile(data, s.Name), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(filepath.Join(root, "public")) // for example, the disk is not mounted
	if err := s.prepare(data, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "public")); err == nil {
		t.Fatal("recreated a folder that was synced before")
	}
}

func TestCommandsOnSpaces(t *testing.T) {
	data := t.TempDir()
	d := &daemon{data: data, st: status{Spaces: []spaceStatus{{Name: "Me"}, {Name: "Public"}}}}
	fresh := func(i int, id string) {
		d.space(i, "x", "", func(s *spaceStatus) { s.LastSync, s.Result.DeleteID = time.Now(), id })
	}
	check := func(why string, err error, ok bool) {
		t.Helper()
		if (err == nil) != ok {
			t.Fatalf("%s: %v", why, err)
		}
	}
	d.report("connected", "")
	fresh(0, "")
	check("never synced", showStatus(data, true), false)
	check("unknown space", setPaused(data, "../x", true), false)
	check("pause", setPaused(data, "Public", true), true)
	check("a paused space is fine", showStatus(data, true), true)
	check("resume", setPaused(data, "Public", false), true)
	check("resume twice", setPaused(data, "Public", false), false)
	fresh(1, "abc")
	check("held-back deletion", showStatus(data, true), false)
	check("approve a wrong ID", approve(data, "wrong"), false)
	check("approve", approve(data, "abc"), true)
	if _, err := os.Stat(dbFile(data, "Public")); err != nil {
		t.Fatalf("approval went elsewhere: %v", err)
	}
	check("nothing to fetch", fetch(data, "Public", ""), false)

	// A first sync that takes days is fine while it moves, and not once it stops.
	d.space(1, "syncing", "", func(s *spaceStatus) { s.LastSync, s.Result.DeleteID = time.Time{}, "" })
	d.progress(1, syncer.Progress{Phase: "transferring", Updated: time.Now()})
	check("long first sync", showStatus(data, true), true)
	d.progress(1, syncer.Progress{Phase: "transferring", Updated: time.Now().Add(-time.Hour)})
	check("stuck first sync", showStatus(data, true), false)
}
