// Command olc-sync keeps a local folder in sync with a Lenovo Personal Cloud NAS.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/DanielHou315/open-lenovo-cloud/internal/lenovo"
	"github.com/DanielHou315/open-lenovo-cloud/internal/memenet"
	"github.com/DanielHou315/open-lenovo-cloud/internal/netstack"
	"github.com/DanielHou315/open-lenovo-cloud/internal/oneapi"
	"github.com/DanielHou315/open-lenovo-cloud/internal/syncer"
)

const usage = `usage: olc-sync <command>

  run              sync until stopped
  login            sign in to the Lenovo account
  status           show what the running sync is doing
  status --check   exit with an error if syncing is not working
  approve <id>     allow a large deletion that is being held back

Environment: OLC_DATA_DIR (credentials and database), OLC_SYNC_DIR (the folder),
OLC_INTERVAL (how often to look for changes on the NAS, default 5m).
`

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func defaultDataDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(d) {
		return filepath.Join(d, "open-lenovo-cloud")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "open-lenovo-cloud")
}

func main() {
	log.SetFlags(log.LstdFlags)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	data := env("OLC_DATA_DIR", defaultDataDir())
	args := os.Args[1:]
	if len(args) == 0 {
		args = []string{"help"}
	}
	var err error
	switch {
	case args[0] == "run" && len(args) == 1:
		err = run(ctx, data)
	case args[0] == "login" && len(args) == 1:
		err = login(ctx, data)
	case args[0] == "status":
		err = showStatus(data, len(args) == 2 && args[1] == "--check")
	case args[0] == "approve" && len(args) == 2:
		err = approve(data, args[1])
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "olc-sync:", err)
		os.Exit(1)
	}
}

func login(ctx context.Context, data string) error {
	if err := os.MkdirAll(data, 0o700); err != nil {
		return err
	}
	if _, err := machineID(data); err != nil {
		return err
	}
	opts := lenovo.InteractiveLoginOpts{PromptOut: os.Stdout, Stdin: os.Stdin}
	if old, err := lenovo.LoadSession(sessionFile(data)); err == nil {
		opts.DeviceUUID = old.DeviceUUID
	}
	s, err := lenovo.NewClient().InteractiveLogin(ctx, opts)
	if err != nil {
		return err
	}
	if err := lenovo.SaveSession(sessionFile(data), s); err != nil {
		return err
	}
	fmt.Printf("\nSigned in. %d device(s) on this account.\n", len(s.Devices))
	return nil
}

func dbFile(data string) string { return filepath.Join(data, "sync.db") }

type status struct {
	State    string        `json:"state"`
	Detail   string        `json:"detail,omitempty"`
	LastSync time.Time     `json:"last_sync"` // last complete comparison of both sides
	Updated  time.Time     `json:"updated"`
	Result   syncer.Result `json:"result"`
}

func readStatus(data string) (status, error) {
	var s status
	b, err := os.ReadFile(filepath.Join(data, "status.json"))
	if err != nil {
		return s, fmt.Errorf("no status yet; is it running? (%w)", err)
	}
	return s, json.Unmarshal(b, &s)
}

func showStatus(data string, check bool) error {
	s, err := readStatus(data)
	if err != nil {
		return err
	}
	fmt.Println("state:    ", s.State)
	if s.Detail != "" {
		fmt.Println("detail:   ", s.Detail)
	}
	if !s.LastSync.IsZero() {
		fmt.Printf("last sync: %s (%s ago)\n", s.LastSync.Local().Format(time.DateTime), time.Since(s.LastSync).Round(time.Second))
	}
	fmt.Printf("files:     %d in sync, %d changes waiting\n", s.Result.Tracked, s.Result.Waiting)
	names := make([]string, 0, len(s.Result.Failed))
	for p := range s.Result.Failed {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		fmt.Printf("problem:   %s: %s\n", p, s.Result.Failed[p])
	}
	if s.Result.DeleteID != "" {
		fmt.Printf("\n%d deletions are held back because they affect most of your files:\n", len(s.Result.Deletions))
		for i, p := range s.Result.Deletions {
			if i == 20 {
				fmt.Printf("  ... and %d more\n", len(s.Result.Deletions)-i)
				break
			}
			fmt.Println(" ", p)
		}
		fmt.Println("If you meant to delete them:  olc-sync approve", s.Result.DeleteID)
	}
	if check {
		if s.State == "stopped" || s.State == "sign-in needed" || s.Result.DeleteID != "" {
			return errors.New("needs attention")
		}
		// A long transfer keeps a run busy, so allow for that.
		if time.Since(s.Updated) > 45*time.Minute || time.Since(s.LastSync) > 2*time.Hour {
			return errors.New("no recent sync")
		}
	}
	return nil
}

func approve(data, id string) error {
	s, err := readStatus(data)
	if err != nil {
		return err
	}
	if id != s.Result.DeleteID {
		return fmt.Errorf("no deletion with ID %q is waiting", id)
	}
	if err := syncer.Approve(dbFile(data), id); err != nil {
		return err
	}
	fmt.Printf("Approved %d deletions. They go to the recycle bin or %s, on the next run.\n", len(s.Result.Deletions), ".olc-trash")
	return nil
}

type daemon struct {
	data   string
	every  time.Duration
	engine *syncer.Engine
	tok    *tokens
	wake   <-chan struct{}
	st     status
}

func (d *daemon) report(state, detail string) {
	if state != d.st.State || detail != d.st.Detail {
		log.Printf("%s %s", state, detail)
	}
	d.st.State, d.st.Detail, d.st.Updated = state, detail, time.Now()
	b, _ := json.MarshalIndent(d.st, "", "  ")
	tmp := filepath.Join(d.data, "status.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		err = os.Rename(tmp, filepath.Join(d.data, "status.json"))
		if err != nil {
			log.Printf("write status: %v", err)
		}
	}
}

func run(ctx context.Context, data string) error {
	root := env("OLC_SYNC_DIR", "")
	if root == "" {
		return errors.New("OLC_SYNC_DIR is not set")
	}
	every, err := time.ParseDuration(env("OLC_INTERVAL", "5m"))
	if err != nil || every < 10*time.Second {
		return errors.New("OLC_INTERVAL must be a duration of at least 10s, like 5m")
	}
	if err := os.MkdirAll(data, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(data, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another olc-sync is already running with this data folder")
	}
	engine, err := syncer.New(syncer.Config{Root: root, DBFile: dbFile(data), Logf: log.Printf})
	if err != nil {
		return err
	}
	defer engine.Close()
	d := &daemon{data: data, every: every, engine: engine, tok: &tokens{file: sessionFile(data), lc: lenovo.NewClient()}}
	if d.wake, err = syncer.Watch(ctx, root, 5*time.Second, log.Printf); err != nil {
		log.Printf("no file watcher, relying on periodic scans: %v", err)
	}
	if old, err := readStatus(data); err == nil {
		d.st.LastSync, d.st.Result = old.LastSync, old.Result
	}

	wait := 5 * time.Second
	for {
		d.report("connecting", "")
		synced, err := d.connected(ctx)
		if ctx.Err() != nil {
			d.report("not running", "")
			return nil
		}
		if synced {
			wait = 5 * time.Second
		}
		pause := wait
		switch {
		case errors.Is(err, errLogin):
			d.report("sign-in needed", err.Error())
			pause = 15 * time.Second // costs nothing: it only looks for a new session file
			if _, lerr := d.tok.load(); lerr == nil {
				pause = 10 * time.Minute // Lenovo said no: do not hammer it
				d.waitForLogin(ctx, pause)
				continue
			}
		case errors.Is(err, memenet.ErrDeviceRefused):
			d.report("stopped", err.Error())
			pause = 30 * time.Minute
		default:
			d.report("offline", fmt.Sprintf("%v; trying again in %s", err, pause))
			wait = min(2*wait, 5*time.Minute)
		}
		if !sleep(ctx, pause, nil) {
			d.report("not running", "")
			return nil
		}
	}
}

// waitForLogin returns early when `olc-sync login` writes a new session.
func (d *daemon) waitForLogin(ctx context.Context, limit time.Duration) {
	stamp := func() time.Time {
		if fi, err := os.Stat(sessionFile(d.data)); err == nil {
			return fi.ModTime()
		}
		return time.Time{}
	}
	before := stamp()
	for end := time.Now().Add(limit); time.Now().Before(end) && stamp().Equal(before); {
		if !sleep(ctx, 5*time.Second, nil) {
			return
		}
	}
}

func sleep(ctx context.Context, d time.Duration, wake <-chan struct{}) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
	case <-wake:
	}
	return true
}

func pickNAS(peers []memenet.Peer, devices []lenovo.Device) (memenet.Peer, error) {
	for _, p := range peers {
		for _, d := range devices {
			if d.Domain != "" && d.Domain == p.Domain {
				return p, nil
			}
		}
	}
	if len(peers) == 1 && len(devices) == 0 {
		return peers[0], nil
	}
	return memenet.Peer{}, errors.New("none of the devices online is this account's NAS")
}

// connected runs over one VPN connection until it fails. synced reports whether
// at least one full comparison succeeded.
func (d *daemon) connected(ctx context.Context) (synced bool, err error) {
	s, err := d.tok.load()
	if err != nil {
		return false, err
	}
	if s.MemeAccount == "" || s.MemePassword == "" {
		return false, errLogin
	}
	id, err := machineID(d.data)
	if err != nil {
		return false, err
	}
	d.tok.keepFresh(ctx)
	vpn, err := memenet.Connect(ctx, memenet.Config{Account: s.MemeAccount, Password: s.MemePassword,
		HashedPassword: s.MemeHashed, MachineID: id, DeviceName: "open-lenovo-cloud"})
	if err != nil {
		return false, err
	}
	defer vpn.Close()
	wctx, cancel := context.WithTimeout(ctx, time.Minute)
	peers, err := vpn.WaitPeers(wctx)
	cancel()
	if err != nil {
		return false, errors.New("the VPN is up, but the NAS is not online")
	}
	nas, err := pickNAS(peers, s.Devices)
	if err != nil {
		return false, err
	}
	stack, err := netstack.New(ctx, vpn.ClientVIP(), 1400, vpn, nil)
	if err != nil {
		return false, err
	}
	defer stack.Close()
	tr := &http.Transport{MaxIdleConnsPerHost: 8, IdleConnTimeout: 30 * time.Second,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			return stack.DialTCP(ctx, nas.VIP, 80)
		}}
	defer tr.CloseIdleConnections()
	d.engine.SetAPI(&oneapi.Client{Base: "http://" + nas.VIP.String(), HTTP: &http.Client{Transport: tr}, Token: d.tok.get})
	log.Printf("connected to %q", nas.Name)

	for {
		d.report("syncing", "")
		res, err := d.engine.Cycle(ctx)
		if ctx.Err() != nil {
			return synced, ctx.Err()
		}
		next := d.every
		switch {
		case errors.Is(err, syncer.ErrMarker):
			d.report("stopped", err.Error()+". Nothing was changed; see docs/sync.md")
		case err != nil:
			if oneapi.IsAuth(err) {
				err = fmt.Errorf("%w (%v)", errLogin, err)
			}
			return synced, err
		default:
			synced = true
			d.st.LastSync, d.st.Result = time.Now(), res
			switch {
			case res.DeleteID != "":
				d.report("waiting for approval", fmt.Sprintf("%d deletions held back; see `olc-sync status`", len(res.Deletions)))
				next = min(next, time.Minute)
			case res.Waiting > 0:
				d.report("syncing", fmt.Sprintf("%d changes waiting", res.Waiting))
				next = min(next, time.Minute)
			default:
				d.report("up to date", "")
			}
			if res.Paused > 0 {
				next = time.Second
			}
		}
		if !sleep(ctx, next, d.wake) {
			return synced, ctx.Err()
		}
		d.tok.keepFresh(ctx)
	}
}
