package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/DanielHou315/open-lenovo-cloud/internal/lenovo"
	"github.com/DanielHou315/open-lenovo-cloud/internal/memenet"
	"github.com/DanielHou315/open-lenovo-cloud/internal/netstack"
	"github.com/DanielHou315/open-lenovo-cloud/internal/tun"
)

type forwardList []string

func (f *forwardList) String() string { return strings.Join(*f, ",") }
func (f *forwardList) Set(v string) error {
	*f = append(*f, v)
	return nil
}

func main() {
	var (
		mode         = flag.String("mode", "forward", "operating mode: login, refresh, forward (rootless TCP proxy), tun (full L3 TUN), probe (verify NAS services)")
		account      = flag.String("account", os.Getenv("MEMENET_ACCOUNT"), "MemeNet account (env: MEMENET_ACCOUNT)")
		password     = flag.String("password", os.Getenv("MEMENET_PASSWORD"), "MemeNet password (env: MEMENET_PASSWORD)")
		hashedPW     = flag.Bool("hashed", strings.EqualFold(os.Getenv("MEMENET_HASHED_PASSWORD"), "true"), "password is already a 32-char hex MD5 hash")
		algoLevel    = flag.Int("algo-level", envInt("MEMENET_ALGO_LEVEL", 2), "GW cipher level: 1=none, 2=RC4+HMAC-MD5 (default), 3=AES-256-CBC+HMAC-SHA1")
		asHost       = flag.String("as-host", memenet.DefaultASHost, "MemeNet Auth Server host")
		asPort       = flag.Int("as-port", memenet.DefaultASPort, "MemeNet Auth Server TCP port")
		nasVIPFlag   = flag.String("nas-vip", os.Getenv("NAS_VIP"), "target NAS virtual IP (auto-discovered from AS if empty)")
		stateFile    = flag.String("state-file", os.Getenv("OLC_STATE_FILE"), "JSON session state file for credentials + auto-refresh persistence (env: OLC_STATE_FILE)")
		refreshToken = flag.String("refresh-token", os.Getenv("LENOVO_REFRESH_TOKEN"), "Lenovo cloud refresh token for auto-rotation (env: LENOVO_REFRESH_TOKEN)")
		callbackURL  = flag.String("callback-url", lenovo.DefaultCallbackURL, "Passport redirect callback URL for -mode login")
		loginCode    = flag.String("code", "", "non-interactive Passport wust code or full callback URL for -mode login")
		outputFmt    = flag.String("format", "shell", "output format for -mode login/refresh: shell (export ...), env (KEY=VAL), json")
		httpListen   = flag.String("http", "127.0.0.1:8080", "local listen address for HTTP (:80: /oneapi, /qbt, /jsonrpc) forwarding (empty to disable)")
		tunName      = flag.String("tun-name", "olc0", "TUN interface name (Linux only; macOS auto-assigns utunN)")
		machineID    = flag.String("machine-id", os.Getenv("MEMENET_MACHINE_ID"), "fixed device identity (env: MEMENET_MACHINE_ID); the default follows the hostname, and every new one uses up a device slot of the account")
		mtu          = flag.Int("mtu", 1400, "tunnel MTU")
		extraFwds    forwardList
	)
	flag.Var(&extraFwds, "L", "extra TCP forward in form localAddr=remotePort (repeatable, e.g. -L 127.0.0.1:8200=8200)")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch *mode {
	case "login":
		runLogin(ctx, *callbackURL, *loginCode, *stateFile, *outputFmt)
		return
	case "refresh":
		runRefresh(ctx, *refreshToken, *stateFile, *outputFmt)
		return
	}

	// Load credentials/tokens from state file if provided.
	var sess *lenovo.Session
	if *stateFile != "" {
		loaded, err := lenovo.LoadSession(*stateFile)
		if err != nil {
			if *account == "" || *password == "" {
				log.Fatalf("load state file %s failed: %v", *stateFile, err)
			}
			log.Printf("warning: could not load state file %s: %v", *stateFile, err)
		} else {
			sess = loaded
			if *account == "" {
				*account = sess.MemeAccount
			}
			if *password == "" {
				*password = sess.MemePassword
			}
			if *nasVIPFlag == "" && sess.NASVIP != "" {
				*nasVIPFlag = sess.NASVIP
			}
			if *refreshToken == "" && sess.RefreshToken != "" {
				*refreshToken = sess.RefreshToken
			}
		}
	}

	if *account == "" || *password == "" {
		log.Fatalf("missing credentials: run `olc-vpn -mode login`, pass -state-file, or set MEMENET_ACCOUNT/MEMENET_PASSWORD")
	}

	// Start background Lenovo cloud token rotation if we have a refresh token.
	if *refreshToken != "" {
		if sess == nil {
			sess = &lenovo.Session{
				MemeAccount:  *account,
				MemePassword: *password,
				RefreshToken: *refreshToken,
				NASVIP:       *nasVIPFlag,
			}
		} else {
			sess.RefreshToken = *refreshToken
		}
		lenovo.NewClient().StartAutoRefresh(ctx, sess, *stateFile, log.Printf)
	}

	cl, err := memenet.Connect(ctx, memenet.Config{
		Account:        *account,
		Password:       *password,
		HashedPassword: *hashedPW,
		ASHost:         *asHost,
		ASPort:         *asPort,
		AlgoLevel:      *algoLevel,
		MachineID:      *machineID,
		Logf:           log.Printf,
	})
	if err != nil {
		log.Fatalf("memenet connect failed: %v", err)
	}
	defer cl.Close()

	log.Printf("connected: clientVIP=%s gatewayVIP=%s devices=%d", cl.ClientVIP(), cl.GatewayVIP(), len(cl.Devices()))
	for _, d := range cl.Devices() {
		log.Printf("  peer: kind=%s name=%q vip=%s dtype=%d ver=%s", d.Kind, d.Name, d.VIP, d.DeviceType, d.Ver)
	}

	switch *mode {
	case "tun":
		dev, err := tun.Open(*tunName)
		if err != nil {
			log.Fatalf("open TUN failed: %v", err)
		}
		if err := dev.Configure(cl.ClientVIP(), cl.GatewayVIP(), cl.Routes(), *mtu); err != nil {
			_ = dev.Close()
			log.Fatalf("configure TUN %s failed: %v", dev.Name(), err)
		}
		log.Printf("TUN %s up (vip=%s, routes=%v) — press Ctrl+C to stop", dev.Name(), cl.ClientVIP(), cl.Routes())
		if err := tun.Bridge(ctx, dev, cl, log.Printf); err != nil && ctx.Err() == nil {
			log.Fatalf("TUN bridge exited: %v", err)
		}

	case "forward", "probe":
		targetVIP := resolveTargetVIP(*nasVIPFlag, cl.ClientVIP(), sess, cl.Devices())
		if targetVIP == nil {
			wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			if ps, err := cl.WaitPeers(wctx); err == nil {
				targetVIP = ps[0].VIP
			}
			cancel()
		}
		if targetVIP == nil {
			log.Fatalf("could not determine NAS virtual IP (pass -nas-vip or set NAS_VIP)")
		}
		ns, err := netstack.New(ctx, cl.ClientVIP(), uint32(*mtu), cl, log.Printf)
		if err != nil {
			log.Fatalf("netstack init failed: %v", err)
		}
		defer ns.Close()

		if *mode == "probe" {
			runProbe(ctx, ns, targetVIP)
			return
		}

		type fwdSpec struct {
			name   string
			listen string
			port   uint16
		}
		var specs []fwdSpec
		if *httpListen != "" {
			specs = append(specs, fwdSpec{"HTTP (/oneapi, /qbt, /jsonrpc)", *httpListen, 80})
		}
		for _, raw := range extraFwds {
			parts := strings.SplitN(raw, "=", 2)
			if len(parts) != 2 {
				log.Fatalf("invalid -L spec %q (want localAddr=remotePort)", raw)
			}
			p, err := strconv.Atoi(parts[1])
			if err != nil || p <= 0 || p > 65535 {
				log.Fatalf("invalid port in -L %q", raw)
			}
			specs = append(specs, fwdSpec{"TCP", parts[0], uint16(p)})
		}
		if len(specs) == 0 {
			log.Fatalf("no forward ports enabled")
		}

		for _, sp := range specs {
			ln, err := ns.ForwardTCP(ctx, sp.listen, targetVIP, sp.port, log.Printf)
			if err != nil {
				log.Fatalf("failed to start %s forwarder on %s: %v", sp.name, sp.listen, err)
			}
			defer ln.Close()
			log.Printf("forwarding %-30s %s -> %s:%d", sp.name, ln.Addr(), targetVIP, sp.port)
		}
		log.Printf("ready — press Ctrl+C to stop")
		<-ctx.Done()

	default:
		log.Fatalf("unknown mode %q (want login, refresh, forward, tun, or probe)", *mode)
	}
}

func runLogin(ctx context.Context, callbackURL, code, stateFile, format string) {
	lc := lenovo.NewClient()
	var (
		sess *lenovo.Session
		err  error
	)
	if code != "" {
		sess, err = lc.ExchangeCode(ctx, code, "")
		if err == nil && len(sess.Devices) == 0 && sess.AccessToken != "" {
			if devs, derr := lc.ListDevices(ctx, sess.AccessToken); derr == nil && len(devs) > 0 {
				sess.Devices = devs
				for _, d := range devs {
					if d.VIP != "" {
						sess.NASVIP = d.VIP
						break
					}
				}
			}
		}
	} else {
		sess, err = lc.InteractiveLogin(ctx, lenovo.InteractiveLoginOpts{
			CallbackURL: callbackURL,
			PromptOut:   os.Stderr,
			Stdin:       os.Stdin,
		})
	}
	if err != nil {
		log.Fatalf("lenovo login failed: %v", err)
	}
	if stateFile != "" {
		if err := lenovo.SaveSession(stateFile, sess); err != nil {
			log.Fatalf("save state file %s failed: %v", stateFile, err)
		}
		fmt.Fprintf(os.Stderr, "Saved session to %s (mode 0600)\n", stateFile)
	}
	printSession(os.Stdout, sess, format)
}

func runRefresh(ctx context.Context, refreshToken, stateFile, format string) {
	var sess *lenovo.Session
	if stateFile != "" {
		loaded, err := lenovo.LoadSession(stateFile)
		if err != nil {
			log.Fatalf("load state file %s failed: %v", stateFile, err)
		}
		sess = loaded
		if refreshToken == "" {
			refreshToken = sess.RefreshToken
		}
	}
	if refreshToken == "" {
		log.Fatalf("missing refresh token: pass -refresh-token, -state-file, or set LENOVO_REFRESH_TOKEN")
	}
	res, err := lenovo.NewClient().Refresh(ctx, refreshToken)
	if err != nil {
		log.Fatalf("token refresh failed: %v", err)
	}
	if sess == nil {
		sess = &lenovo.Session{}
	}
	sess.AccessToken = res.AccessToken
	sess.RefreshToken = res.RefreshToken
	sess.ExpiresIn = res.ExpiresIn
	sess.ExpiresAt = res.ExpiresAt
	sess.UpdatedAt = time.Now().UTC()
	if stateFile != "" {
		if err := lenovo.SaveSession(stateFile, sess); err != nil {
			log.Fatalf("save state file %s failed: %v", stateFile, err)
		}
		fmt.Fprintf(os.Stderr, "Updated session in %s\n", stateFile)
	}
	printSession(os.Stdout, sess, format)
}

func printSession(w io.Writer, s *lenovo.Session, format string) {
	switch format {
	case "json":
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(s)
	case "env":
		writeKV(w, "", "MEMENET_ACCOUNT", s.MemeAccount)
		writeKV(w, "", "MEMENET_PASSWORD", s.MemePassword)
		writeKV(w, "", "LENOVO_ACCESS_TOKEN", s.AccessToken)
		writeKV(w, "", "LENOVO_REFRESH_TOKEN", s.RefreshToken)
		if s.NASVIP != "" {
			writeKV(w, "", "NAS_VIP", s.NASVIP)
		}
	default: // "shell"
		writeKV(w, "export ", "MEMENET_ACCOUNT", s.MemeAccount)
		writeKV(w, "export ", "MEMENET_PASSWORD", s.MemePassword)
		writeKV(w, "export ", "LENOVO_ACCESS_TOKEN", s.AccessToken)
		writeKV(w, "export ", "LENOVO_REFRESH_TOKEN", s.RefreshToken)
		if s.NASVIP != "" {
			writeKV(w, "export ", "NAS_VIP", s.NASVIP)
		}
	}
}

func writeKV(w io.Writer, prefix, key, val string) {
	if val == "" {
		return
	}
	if prefix == "" {
		fmt.Fprintf(w, "%s=%s\n", key, val)
		return
	}
	// Single-quote shell escaping.
	escaped := strings.ReplaceAll(val, "'", `'\''`)
	fmt.Fprintf(w, "%s%s='%s'\n", prefix, key, escaped)
}

func resolveTargetVIP(override string, selfVIP net.IP, sess *lenovo.Session, devices []memenet.PeerDevice) net.IP {
	if override != "" {
		if ip := net.ParseIP(override).To4(); ip != nil {
			return ip
		}
		// Allow passing a NAS domain name in -nas-vip / NAS_VIP as well.
		if ips, err := net.LookupIP(override); err == nil {
			for _, ip := range ips {
				if v4 := ip.To4(); v4 != nil {
					return v4
				}
			}
		}
	}
	if sess != nil {
		if ip := net.ParseIP(sess.NASVIP).To4(); ip != nil {
			return ip
		}
		for _, d := range sess.Devices {
			if ip := net.ParseIP(d.VIP).To4(); ip != nil {
				return ip
			}
			if d.Domain != "" {
				if ips, err := net.LookupIP(d.Domain); err == nil {
					for _, ip := range ips {
						if v4 := ip.To4(); v4 != nil {
							return v4
						}
					}
				}
			}
		}
	}
	// Prefer non-gateway peers from AS that aren't ourselves.
	for _, pass := range []string{"smartnode", "device"} {
		for _, d := range devices {
			if d.Kind != pass {
				continue
			}
			if ip := net.ParseIP(d.VIP).To4(); ip != nil && !ip.Equal(selfVIP) {
				return ip
			}
		}
	}
	return nil
}

func runProbe(ctx context.Context, ns *netstack.Stack, vip net.IP) {
	log.Printf("probing NAS %s over pure-Go MemeNet tunnel...", vip)

	for _, tc := range []struct {
		name string
		port uint16
		req  string
	}{
		{"HTTP /qbt", 80, "GET /qbt/api/v2/app/version HTTP/1.1\r\nHost: nas\r\nConnection: close\r\n\r\n"},
	} {
		t0 := time.Now()
		dctx, cancel := context.WithTimeout(ctx, 6*time.Second)
		c, err := ns.DialTCP(dctx, vip, tc.port)
		cancel()
		if err != nil {
			log.Printf("  %-10s (:%d): FAILED (%v)", tc.name, tc.port, err)
			continue
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = c.Write([]byte(tc.req))
		buf := make([]byte, 256)
		n, _ := c.Read(buf)
		c.Close()
		firstLine := strings.SplitN(string(buf[:n]), "\r\n", 2)[0]
		log.Printf("  %-10s (:%d): %s (%v)", tc.name, tc.port, firstLine, time.Since(t0).Round(time.Millisecond))
	}
}

func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}
