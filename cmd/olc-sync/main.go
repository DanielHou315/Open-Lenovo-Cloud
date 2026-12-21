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
	"sync"
	"sync/atomic"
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
OLC_INTERVAL (how often to look for changes on the NAS, default 5m),
OLC_SPACES (shared spaces to sync too, as folder=NAS path: "public=public").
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

type status struct {
	State   string        `json:"state"`
	Detail  string        `json:"detail,omitempty"`
	Updated time.Time     `json:"updated"`
	Spaces  []spaceStatus `json:"spaces"`
}

type spaceStatus struct {
	Name     string        `json:"name"` // empty for the personal space
	State    string        `json:"state"`
	Detail   string        `json:"detail,omitempty"`
	LastSync time.Time     `json:"last_sync"` // last complete comparison of both sides
	Result   syncer.Result `json:"result"`
}

func (s spaceStatus) title() string {
	if s.Name == "" {
		return "personal space"
	}
	return s.Name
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
	fmt.Println("connection:", s.State)
	if s.Detail != "" {
		fmt.Println("detail:    ", s.Detail)
	}
	bad := s.State == "stopped" || s.State == "sign-in needed"
	// A long transfer keeps a run busy, so allow for that.
	old := time.Since(s.Updated) > 45*time.Minute
	for _, sp := range s.Spaces {
		showSpace(sp)
		bad = bad || sp.State == "stopped" || sp.Result.DeleteID != ""
		old = old || time.Since(sp.LastSync) > 2*time.Hour
	}
	switch {
	case check && bad:
		return errors.New("needs attention")
	case check && old:
		return errors.New("no recent sync")
	}
	return nil
}

func showSpace(s spaceStatus) {
	fmt.Printf("\n%s: %s\n", s.title(), s.State)
	if s.Detail != "" {
		fmt.Println("  detail:   ", s.Detail)
	}
	if !s.LastSync.IsZero() {
		fmt.Printf("  last sync: %s (%s ago)\n", s.LastSync.Local().Format(time.DateTime), time.Since(s.LastSync).Round(time.Second))
	}
	fmt.Printf("  files:     %d in sync, %d changes waiting\n", s.Result.Tracked, s.Result.Waiting)
	names := make([]string, 0, len(s.Result.Failed))
	for p := range s.Result.Failed {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		fmt.Printf("  problem:   %s: %s\n", p, s.Result.Failed[p])
	}
	if s.Result.DeleteID != "" {
		fmt.Printf("  %d deletions are held back because they affect most of the files:\n", len(s.Result.Deletions))
		for i, p := range s.Result.Deletions {
			if i == 20 {
				fmt.Printf("    ... and %d more\n", len(s.Result.Deletions)-i)
				break
			}
			fmt.Println("   ", p)
		}
		fmt.Println("  If you meant to delete them:  olc-sync approve", s.Result.DeleteID)
	}
}

func approve(data, id string) error {
	s, err := readStatus(data)
	if err != nil {
		return err
	}
	for _, sp := range s.Spaces {
		if id == "" || id != sp.Result.DeleteID {
			continue
		}
		if err := syncer.Approve((&space{Name: sp.Name}).dbFile(data), id); err != nil {
			return err
		}
		fmt.Printf("Approved %d deletions. They go to the recycle bin or .olc-trash, on the next run.\n", len(sp.Result.Deletions))
		return nil
	}
	return fmt.Errorf("no deletion with ID %q is waiting", id)
}

type daemon struct {
	data   string
	every  time.Duration
	spaces []*space
	tok    *tokens

	mu sync.Mutex
	st status // st.Spaces matches spaces
}

// report publishes the state of the connection.
func (d *daemon) report(state, detail string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if state != d.st.State || detail != d.st.Detail {
		log.Printf("%s %s", state, detail)
	}
	d.st.State, d.st.Detail = state, detail
	d.save()
}

// space publishes the state of one space.
func (d *daemon) space(i int, state, detail string, change func(*spaceStatus)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := &d.st.Spaces[i]
	if state != s.State || detail != s.Detail {
		log.Printf("%s: %s %s", s.title(), state, detail)
	}
	s.State, s.Detail = state, detail
	if change != nil {
		change(s)
	}
	d.save()
}

func (d *daemon) save() {
	d.st.Updated = time.Now()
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
	spaces, err := parseSpaces(env("OLC_SPACES", ""))
	if err != nil {
		return err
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
	d := &daemon{data: data, every: every, spaces: spaces, tok: &tokens{file: sessionFile(data), lc: lenovo.NewClient()}}
	old, _ := readStatus(data)
	var names []string
	for _, s := range spaces[1:] {
		names = append(names, s.Name)
	}
	for _, s := range spaces {
		if err := s.prepare(data, root); err != nil {
			return err
		}
		cfg := syncer.Config{Root: filepath.Join(root, s.Name), Remote: s.Remote, DBFile: s.dbFile(data)}
		st := spaceStatus{Name: s.Name}
		cfg.Logf = func(f string, a ...any) { log.Printf("%s: %s", st.title(), fmt.Sprintf(f, a...)) }
		if s.Name == "" {
			cfg.Skip = names
		} else {
			cfg.Transfers = 2 // leave room for the personal space
		}
		if s.engine, err = syncer.New(cfg); err != nil {
			return err
		}
		defer s.engine.Close()
		if s.wake, err = syncer.Watch(ctx, cfg.Root, 5*time.Second, cfg.Logf, cfg.Skip...); err != nil {
			cfg.Logf("no file watcher, relying on periodic scans: %v", err)
		}
		for _, o := range old.Spaces {
			if o.Name == s.Name {
				st = o
			}
		}
		d.st.Spaces = append(d.st.Spaces, st)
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
	api := &oneapi.Client{Base: "http://" + nas.VIP.String(), HTTP: &http.Client{Transport: tr}, Token: d.tok.get}
	d.report("connected", nas.Name)

	// The spaces share the connection, so when one finds it broken, all stop.
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var wg sync.WaitGroup
	var any atomic.Bool
	for i, s := range d.spaces {
		s.engine.SetAPI(api)
		wg.Add(1)
		go func() {
			defer wg.Done()
			stop(d.syncSpace(ctx, i, &any))
		}()
	}
	wg.Wait()
	return any.Load(), context.Cause(ctx)
}

// syncSpace keeps one space in sync until the connection fails.
func (d *daemon) syncSpace(ctx context.Context, i int, synced *atomic.Bool) error {
	s := d.spaces[i]
	for {
		d.space(i, "syncing", "", nil)
		start := time.Now()
		res, err := s.engine.Cycle(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		next := d.every
		switch {
		case errors.Is(err, syncer.ErrMarker):
			d.space(i, "stopped", err.Error()+". Nothing was changed; see docs/sync.md", nil)
		case oneapi.IsAuth(err):
			return fmt.Errorf("%w (%v)", errLogin, err)
		case syncer.IsNet(err):
			return err
		case err != nil: // about this space only
			d.space(i, "problem", err.Error(), nil)
		default:
			synced.Store(true)
			state, detail := "up to date", ""
			switch {
			case res.DeleteID != "":
				state, detail = "waiting for approval", fmt.Sprintf("%d deletions held back; see `olc-sync status`", len(res.Deletions))
				next = min(next, time.Minute)
			case res.Waiting > 0:
				state, detail = "syncing", fmt.Sprintf("%d changes waiting", res.Waiting)
				next = min(next, time.Minute)
			case res.Done == 0: // listing a large space takes minutes; do not do it all day
				next = max(next, 4*time.Since(start))
			}
			d.space(i, state, detail, func(st *spaceStatus) { st.LastSync, st.Result = time.Now(), res })
			if res.Paused > 0 {
				next = time.Second
			}
		}
		if !sleep(ctx, next, s.wake) {
			return ctx.Err()
		}
		d.tok.keepFresh(ctx)
	}
}
