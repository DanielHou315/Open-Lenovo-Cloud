package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/DanielHou315/open-lenovo-cloud/internal/lenovo"
	"github.com/DanielHou315/open-lenovo-cloud/internal/memenet"
)

func TestTokens(t *testing.T) {
	refreshes, refuse := 0, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse {
			fmt.Fprint(w, `{"result":false,"error":{"code":-1,"msg":"expired"}}`)
			return
		}
		refreshes++
		fmt.Fprintf(w, `{"result":true,"data":{"access_token":"a%d","refresh_token":"r%d","expires_in":3600}}`, refreshes, refreshes)
	}))
	defer srv.Close()
	dir, ctx := t.TempDir(), context.Background()
	lc := lenovo.NewClient()
	lc.CenterURL = srv.URL
	tok := &tokens{file: sessionFile(dir), lc: lc}
	get := func(rejected bool, want string) {
		t.Helper()
		if got, err := tok.get(ctx, rejected); err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
	if _, err := tok.get(ctx, false); !errors.Is(err, errLogin) {
		t.Fatalf("no session: %v", err)
	}
	save := func(s lenovo.Session) {
		if err := lenovo.SaveSession(tok.file, &s); err != nil {
			t.Fatal(err)
		}
	}
	save(lenovo.Session{MemeAccount: "m", AccessToken: "a0", RefreshToken: "r0", UpdatedAt: time.Now()})
	get(false, "a0")
	get(true, "a1") // refused by the NAS: renew
	save(lenovo.Session{MemeAccount: "m", AccessToken: "fresh login", RefreshToken: "r"})
	get(true, "fresh login") // a new login wins over renewing
	save(lenovo.Session{MemeAccount: "m", AccessToken: "old", RefreshToken: "r", ExpiresIn: 3600, UpdatedAt: time.Now().Add(-50 * time.Minute)})
	tok.keepFresh(ctx)
	get(false, "a2")
	if s, err := lenovo.LoadSession(tok.file); err != nil || s.RefreshToken != "r2" || s.MemeAccount != "m" {
		t.Fatalf("saved session %+v, %v", s, err)
	}
	if fi, _ := os.Stat(tok.file); fi.Mode().Perm() != 0o600 {
		t.Fatalf("session file mode %v", fi.Mode())
	}
	refuse = true
	if _, err := tok.get(ctx, true); !errors.Is(err, errLogin) {
		t.Fatalf("refused refresh: %v", err)
	}
	srv.Close() // offline is not a reason to ask for a new sign-in
	if _, err := tok.get(ctx, true); err == nil || errors.Is(err, errLogin) {
		t.Fatalf("offline refresh: %v", err)
	}
}

func TestMachineIDIsPermanent(t *testing.T) {
	dir := t.TempDir()
	a, err := machineID(dir)
	b, err2 := machineID(dir)
	if err != nil || err2 != nil || len(a) != 32 || a != b {
		t.Fatalf("%q %v, %q %v", a, err, b, err2)
	}
}

func TestPickNAS(t *testing.T) {
	peers := []memenet.Peer{{ID: "1", Domain: "phone"}, {ID: "2", Domain: "nas"}}
	if p, err := pickNAS(peers, []lenovo.Device{{Domain: "nas"}}); err != nil || p.ID != "2" {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := pickNAS(peers[:1], []lenovo.Device{{Domain: "nas"}}); err == nil {
		t.Fatal("would sync with somebody else's device")
	}
}
