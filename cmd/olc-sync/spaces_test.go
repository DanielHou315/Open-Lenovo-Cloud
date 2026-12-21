package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseSpaces(t *testing.T) {
	got, err := parseSpaces(" public=public/, 电影=group/1_a/电影 ,")
	if err != nil || len(got) != 3 || got[0].Remote != "/" || got[1].Remote != "public" || got[2].Name != "电影" || got[2].Remote != "group/1_a/电影" {
		t.Fatalf("%+v, %v", got, err)
	}
	for _, bad := range []string{"public", "=public", "a/b=public", ".olc-tmp=public", "a=/", "a=/public", "a=../x", "a=public/../x",
		"a=public,b=public/x", "a=public/x,b=public", "a=public,A=group/1"} {
		if _, err := parseSpaces(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := parseSpaces("a=public/x,b=public/xy"); err != nil {
		t.Error(err)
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
	if err := os.WriteFile(s.dbFile(data), nil, 0o600); err != nil {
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

func TestReportNeedsAttention(t *testing.T) {
	data := t.TempDir()
	d := &daemon{data: data, st: status{Spaces: []spaceStatus{{}, {Name: "public"}}}}
	fresh := func(i int, state, id string) {
		d.space(i, state, "", func(s *spaceStatus) { s.LastSync, s.Result.DeleteID = time.Now(), id })
	}
	d.report("connected", "")
	fresh(0, "up to date", "")
	fresh(1, "up to date", "")
	if err := showStatus(data, true); err != nil {
		t.Fatal(err)
	}
	fresh(1, "waiting for approval", "abc")
	if err := showStatus(data, true); err == nil {
		t.Fatal("a held-back deletion in a shared space went unnoticed")
	}
	if err := approve(data, "wrong"); err == nil {
		t.Fatal("approved a wrong ID")
	}
	if err := approve(data, "abc"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(data, "sync.public.db")); err != nil {
		t.Fatalf("approval went elsewhere: %v", err)
	}
}
