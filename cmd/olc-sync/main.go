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
	"slices"
	"sort"
	"strings"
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

See what is going on:
  status                  what each space is doing, and what needs you
  status --check          exit with an error if syncing is not working
  spaces                  the folders on the NAS, their size, and which are synced

Choose what to sync (the running sync applies changes within seconds):
  add <name> <NAS path> [--keep]
                          sync a NAS folder into the subfolder <name>. NAS paths:
                            /             your personal space
                            public        the public space, or one folder of it: public/films
                            group/<id>    a group space; see "olc-sync spaces"
                          With --keep, files deleted or moved away here stay on the NAS.
  remove <name>           stop syncing a space; its local files stay
  pause <name>            stop syncing a space for now, until it is resumed
  resume <name>           continue a paused space

Act on what status reports:
  approve <id>            allow a large deletion that is being held back
  fetch <space> [path]    download again what a "keep" space has on the NAS only
  login                   sign in to the Lenovo account

  run                     sync until stopped (what the container does)
  help                    show this text

Files:
  spaces.conf    the spaces, in $XDG_CONFIG_HOME/open-lenovo-cloud (default ~/.config/...),
                 or OLC_CONFIG_DIR; one "name = NAS path [keep]" per line
  data folder    credentials and databases, in $XDG_DATA_HOME/open-lenovo-cloud
                 (default ~/.local/share/...), or OLC_DATA_DIR

Environment:
  OLC_SYNC_DIR   the local folder; every space gets a subfolder in it
  OLC_INTERVAL   how often to look for changes on the NAS (default 5m)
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
	switch n := len(args); {
	case args[0] == "help" || args[0] == "-h" || args[0] == "--help":
		fmt.Print(usage)
	case args[0] == "spaces" && n == 1:
		err = showSpaces(data)
	case args[0] == "add" && (n == 3 || (n == 4 && args[3] == "--keep")):
		err = addSpace(data, args[1], args[2], n == 4)
	case args[0] == "remove" && n == 2:
		err = removeSpace(data, args[1])
	case (args[0] == "pause" || args[0] == "resume") && n == 2:
		err = setPaused(data, args[1], args[0] == "pause")
	case args[0] == "fetch" && (n == 2 || n == 3):
		err = fetch(data, args[1], strings.Join(args[2:], ""))
	case args[0] == "run" && len(args) == 1:
		err = run(ctx, data)
	case args[0] == "login" && len(args) == 1:
		err = login(ctx, data)
	case args[0] == "status" && (n == 1 || (n == 2 && args[1] == "--check")):
		err = showStatus(data, n == 2)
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
	Config  string        `json:"config_problem,omitempty"` // the spaces file cannot be used
}

type spaceStatus struct {
	Name     string        `json:"name"`
	Remote   string        `json:"remote"`
	Keep     bool          `json:"keep,omitempty"`
	State    string        `json:"state"`
	Detail   string        `json:"detail,omitempty"`
	LastSync time.Time     `json:"last_sync"` // last complete comparison of both sides
	Result   syncer.Result `json:"result"`
	// Of the cycle that runs now, or ran last.
	Progress syncer.Progress `json:"progress"`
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
	if s.State == "sign-in needed" {
		fmt.Println("to do:      olc-sync login")
	}
	if s.Config != "" {
		fmt.Println("spaces:    ", s.Config)
	}
	bad := s.State == "stopped" || s.State == "sign-in needed" || s.Config != ""
	// A long transfer keeps a run busy, so allow for that.
	old := time.Since(s.Updated) > 45*time.Minute
	for _, sp := range s.Spaces {
		if paused(data, sp.Name) {
			sp.State, sp.Detail = "paused", ""
			showSpace(sp)
			continue
		}
		showSpace(sp)
		bad = bad || sp.State == "stopped" || sp.Result.DeleteID != ""
		// A first sync can take days; it is fine as long as it moves.
		moving := sp.State == "syncing" && time.Since(sp.Progress.Updated) < 30*time.Minute
		old = old || (time.Since(sp.LastSync) > 2*time.Hour && !moving)
	}
	if !check {
		fmt.Println("\nMore: olc-sync spaces (what can be synced), add, remove, pause, resume; olc-sync help")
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
	fmt.Printf("\n%s: %s\n  NAS path:  %s (%s)\n", s.Name, s.State, s.Remote, mode(s.Keep))
	if s.Detail != "" {
		fmt.Println("  detail:   ", s.Detail)
	}
	if s.State == "paused" {
		fmt.Println("  to do:     olc-sync resume", s.Name)
	}
	if !s.LastSync.IsZero() {
		fmt.Printf("  last sync: %s (%s ago)\n", s.LastSync.Local().Format(time.DateTime), time.Since(s.LastSync).Round(time.Second))
	}
	if p := s.Progress; s.State == "syncing" && p.Phase != "" && p.Phase != "done" {
		fmt.Printf("  now:       %s", p.Phase)
		switch p.Phase {
		case "listing the NAS":
			fmt.Printf(", %d folders so far", p.Listed)
		case "transferring":
			fmt.Printf(", %d of %d files, %s of %s", p.Done, p.Planned, size(p.Bytes), size(p.TotalBytes))
			if secs := time.Since(p.Started).Seconds(); p.Bytes > 0 && secs > 30 {
				rate := float64(p.Bytes) / secs
				left := time.Duration(float64(p.TotalBytes-p.Bytes)/rate) * time.Second
				fmt.Printf(" at %s/s, about %s left", size(int64(rate)), roughly(left))
			}
		}
		fmt.Println()
	}
	fmt.Printf("  files:     %d in sync, %d changes waiting\n", s.Result.Tracked, s.Result.Waiting)
	if s.Result.Kept > 0 {
		fmt.Printf("  kept:      %d on the NAS only\n", s.Result.Kept)
	}
	names := make([]string, 0, len(s.Result.Failed))
	for p := range s.Result.Failed {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		fmt.Printf("  problem:   %s: %s\n", p, s.Result.Failed[p])
	}
	if s.Result.DeleteID != "" {
		fmt.Printf("  %d deletions are held back because there are so many:\n", len(s.Result.Deletions))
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

// roughly gives a duration to the unit that matters.
func roughly(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d.Hours()/24+0.5))
	case d >= 2*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()+0.5))
	case d >= 2*time.Minute:
		return fmt.Sprintf("%d minutes", int(d.Minutes()+0.5))
	}
	return "a minute or two"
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
		if err := syncer.Approve(dbFile(data, sp.Name), id); err != nil {
			return err
		}
		fmt.Printf("Approved %d deletions. The next run carries them out.\n", len(sp.Result.Deletions))
		return nil
	}
	return fmt.Errorf("no deletion with ID %q is waiting", id)
}

type daemon struct {
	life   context.Context // ends with the program, unlike a connection
	data   string
	root   string
	every  time.Duration
	spaces []*space
	tok    *tokens

	mu sync.Mutex
	st status // st.Spaces matches spaces
}

// configProblem publishes a spaces file that cannot be used, or nil once it can.
func (d *daemon) configProblem(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.st.Config = ""
	if err != nil {
		d.st.Config = err.Error() + "; still syncing as before"
		log.Print(d.st.Config)
	}
	d.save()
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
		log.Printf("%s: %s %s", s.Name, state, detail)
	}
	s.State, s.Detail = state, detail
	if change != nil {
		change(s)
	}
	d.save()
}

// progress publishes how far the running cycle of one space is.
func (d *daemon) progress(i int, p syncer.Progress) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.st.Spaces[i].Progress = p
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
	for {
		spaces, loaded, err := loadConfig()
		if err != nil {
			return err
		}
		sctx, cancel := context.WithCancel(ctx)
		d := &daemon{life: sctx, data: data, root: root, every: every, spaces: spaces, tok: &tokens{file: sessionFile(data), lc: lenovo.NewClient()}}
		var changed atomic.Bool
		go func() {
			if configChanged(sctx, loaded, 3*time.Second, d.configProblem) {
				changed.Store(true)
				cancel()
			}
		}()
		err = d.serve(sctx)
		cancel()
		if err != nil || !changed.Load() || ctx.Err() != nil {
			return err
		}
		log.Printf("the spaces changed; starting again with them")
	}
}

// serve syncs the daemon's spaces until ctx ends.
func (d *daemon) serve(ctx context.Context) error {
	spaces := d.spaces
	old, _ := readStatus(d.data)
	for _, s := range spaces {
		st := spaceStatus{Name: s.Name}
		for _, o := range old.Spaces {
			if o.Name == s.Name && o.Remote == s.Remote {
				st = o
			}
		}
		st.Remote, st.Keep = s.Remote, s.Keep
		d.st.Spaces = append(d.st.Spaces, st)
	}
	defer func() {
		for _, s := range spaces {
			if s.engine != nil {
				s.engine.Close()
			}
		}
	}()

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
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.discover(ctx, api)
	}()
	for i := range d.spaces {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stop(d.syncSpace(ctx, i, api, &any))
		}()
	}
	wg.Wait()
	return any.Load(), context.Cause(ctx)
}

// discover refreshes the list behind `olc-sync spaces`. It is only for information.
func (d *daemon) discover(ctx context.Context, api *oneapi.Client) {
	if fi, err := os.Stat(foundFile(d.data)); err == nil && time.Since(fi.ModTime()) < time.Hour {
		return
	}
	f, err := discover(ctx, api)
	if err == nil {
		var b []byte
		if b, err = json.MarshalIndent(f, "", "  "); err == nil {
			err = os.WriteFile(foundFile(d.data), b, 0o600)
		}
	}
	if err != nil && ctx.Err() == nil {
		log.Printf("could not list the spaces on the NAS: %v", err)
	}
}

// open gets a space ready for its first cycle.
func (d *daemon) open(s *space) error {
	if s.engine != nil {
		return nil
	}
	if err := s.prepare(d.data, d.root); err != nil {
		return err
	}
	logf := func(f string, a ...any) { log.Printf("%s: %s", s.Name, fmt.Sprintf(f, a...)) }
	root := filepath.Join(d.root, s.Name)
	engine, err := syncer.New(syncer.Config{Root: root, Remote: s.Remote, Keep: s.Keep, DBFile: dbFile(d.data, s.Name), Logf: logf})
	if err != nil {
		return err
	}
	s.engine = engine
	if s.wake, err = syncer.Watch(d.life, root, 5*time.Second, logf); err != nil {
		logf("no file watcher, relying on periodic scans: %v", err)
	}
	return nil
}

// idle waits for a moment, a local change, or a pause or resume.
func (d *daemon) idle(ctx context.Context, s *space, limit time.Duration) {
	was := paused(d.data, s.Name)
	end := time.NewTimer(limit)
	defer end.Stop()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for paused(d.data, s.Name) == was {
		select {
		case <-ctx.Done():
			return
		case <-end.C:
			return
		case <-s.wake:
			return
		case <-tick.C:
		}
	}
}

// cycle runs one sync cycle, cut short when the space is paused.
func (d *daemon) cycle(ctx context.Context, s *space) (syncer.Result, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	i := slices.Index(d.spaces, s)
	go func() {
		for sleep(ctx, 2*time.Second, nil) {
			if paused(d.data, s.Name) {
				cancel()
			}
			d.progress(i, s.engine.Progress())
		}
	}()
	res, err := s.engine.Cycle(ctx)
	d.progress(i, s.engine.Progress())
	return res, err
}

// syncSpace keeps one space in sync until the connection fails.
func (d *daemon) syncSpace(ctx context.Context, i int, api *oneapi.Client, synced *atomic.Bool) error {
	s := d.spaces[i]
	for ; ctx.Err() == nil; d.tok.keepFresh(ctx) {
		if paused(d.data, s.Name) {
			d.space(i, "paused", "", nil)
			d.idle(ctx, s, time.Hour)
			continue
		}
		if err := d.open(s); err != nil {
			d.space(i, "stopped", err.Error(), nil)
			d.idle(ctx, s, time.Minute)
			continue
		}
		s.engine.SetAPI(api)
		d.space(i, "syncing", "", nil)
		start := time.Now()
		res, err := d.cycle(ctx, s)
		if ctx.Err() != nil {
			break
		}
		if err != nil && paused(d.data, s.Name) {
			continue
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
		d.idle(ctx, s, next)
	}
	return ctx.Err()
}
