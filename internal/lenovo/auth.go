package lenovo

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultCenterURL   = "https://siot-nas.lenovo.com.cn/oneserver"
	DefaultAppID       = "140CP9LHLEYDHMFH"
	DefaultAppKey      = "7333AF78E8DB675F"
	PassportGatewayURL = "https://passport.lenovo.com/wauthen5/gateway"
	PassportRealm      = "com.lenovo.smartpan"
	DefaultCallbackURL = "https://lestore.lenovo.com/favicon.ico"
)

// Client talks to Lenovo Personal Cloud's center API (siot-nas.lenovo.com.cn/oneserver).
type Client struct {
	CenterURL  string
	AppID      string
	AppKey     string
	HTTPClient *http.Client
}

func NewClient() *Client {
	return &Client{
		CenterURL:  DefaultCenterURL,
		AppID:      DefaultAppID,
		AppKey:     DefaultAppKey,
		HTTPClient: &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *Client) centerURL() string {
	if c.CenterURL != "" {
		return strings.TrimRight(c.CenterURL, "/")
	}
	return DefaultCenterURL
}

func (c *Client) appID() string {
	if c.AppID != "" {
		return c.AppID
	}
	return DefaultAppID
}

func (c *Client) appKey() string {
	if c.AppKey != "" {
		return c.AppKey
	}
	return DefaultAppKey
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// LoginURL returns the Lenovo Passport browser login URL redirecting back to callbackURL.
// Matches smartfamily's exact unencoded query format so Passport's WAF accepts it.
func LoginURL(callbackURL string) string {
	if callbackURL == "" {
		callbackURL = DefaultCallbackURL
	}
	return fmt.Sprintf("%s?lenovoid.action=uilogin&lenovoid.realm=%s&lenovoid.cb=%s",
		PassportGatewayURL, PassportRealm, callbackURL)
}

// Sign computes SHA256(nonce + "#onespace@" + appID + "." + appKey) as lowercase hex.
func Sign(nonce, appID, appKey string) string {
	sum := sha256.Sum256([]byte(nonce + "#onespace@" + appID + "." + appKey))
	return hex.EncodeToString(sum[:])
}

// RandomNonce returns a 6-digit numeric string in [100000, 109999], matching smartfamily.
func RandomNonce() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	n := binary.LittleEndian.Uint32(b[:])%10000 + 100000
	return fmt.Sprintf("%d", n)
}

// RandomUUID generates a random RFC 4122 v4 UUID string.
func RandomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ExtractWust parses a Passport wust code from either a full callback URL,
// a query string, or a bare code.
func ExtractWust(input string) (string, error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return "", errors.New("empty code/URL")
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", fmt.Errorf("parse callback URL: %w", err)
		}
		q := u.Query()
		for _, k := range []string{"lenovoid.wust", "wust", "code"} {
			if v := strings.TrimSpace(q.Get(k)); v != "" {
				return v, nil
			}
		}
		return "", errors.New("callback URL does not contain lenovoid.wust or code parameter")
	}
	if strings.Contains(s, "=") {
		q, err := url.ParseQuery(strings.TrimPrefix(s, "?"))
		if err == nil {
			for _, k := range []string{"lenovoid.wust", "wust", "code"} {
				if v := strings.TrimSpace(q.Get(k)); v != "" {
					return v, nil
				}
			}
		}
	}
	return s, nil
}

// Session holds Lenovo cloud tokens and MemeNet VPN credentials.
type Session struct {
	UID          string    `json:"uid,omitempty"`
	Nickname     string    `json:"nickname,omitempty"`
	DeviceUUID   string    `json:"device_uuid,omitempty"`
	MemeAccount  string    `json:"meme_account"`
	MemePassword string    `json:"meme_password"`
	MemeHashed   bool      `json:"meme_password_hashed,omitempty"` // MemePassword is an MD5 hex digest
	AccessToken  string    `json:"access_token,omitempty"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	ExpiresIn    int64     `json:"expires_in,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	UpdatedAt    time.Time `json:"updated_at,omitempty"`
	NASVIP       string    `json:"nas_vip,omitempty"`
	Devices      []Device  `json:"devices,omitempty"`
}

// Device describes a bound Lenovo Personal Cloud NAS device.
type Device struct {
	SN      string `json:"sn,omitempty"`
	Name    string `json:"name,omitempty"`
	Model   string `json:"model,omitempty"`
	VIP     string `json:"vip,omitempty"`
	LocalIP string `json:"local_ip,omitempty"`
	Domain  string `json:"domain,omitempty"`
	Online  bool   `json:"online,omitempty"`
}

type apiEnvelope struct {
	Result bool            `json:"result"`
	Data   json.RawMessage `json:"data"`
	Error  *struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	} `json:"error"`
}

// ExchangeCode exchanges a Passport wust code for Lenovo tokens + MemeNet VPN credentials.
func (c *Client) ExchangeCode(ctx context.Context, code, deviceUUID string) (*Session, error) {
	wust, err := ExtractWust(code)
	if err != nil {
		return nil, err
	}
	if deviceUUID == "" {
		deviceUUID = RandomUUID()
	}
	nonce := RandomNonce()
	sign := Sign(nonce, c.appID(), c.appKey())

	q := url.Values{}
	q.Set("code", wust)
	q.Set("appid", c.appID())
	q.Set("nonce", nonce)
	q.Set("uuid", deviceUUID)
	q.Set("sign", sign)

	endpoint := c.centerURL() + "/api/v2/oauth/lenovo?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	body, err := c.doJSON(req)
	if err != nil {
		return nil, err
	}

	var data map[string]json.RawMessage
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("decode oauth data: %w", err)
	}

	now := time.Now().UTC()
	sess := &Session{
		UID:          jsonString(data["uid"]),
		Nickname:     jsonString(data["nickname"]),
		DeviceUUID:   deviceUUID,
		AccessToken:  jsonString(data["access_token"]),
		RefreshToken: jsonString(data["refresh_token"]),
		ExpiresIn:    firstInt64(data, "at_expired", "at_expire", "at_expires", "expires_in"),
		UpdatedAt:    now,
	}
	if sess.ExpiresIn > 0 {
		sess.ExpiresAt = now.Add(time.Duration(sess.ExpiresIn) * time.Second)
	}

	if rawMeme, ok := data["memenet"]; ok {
		var meme map[string]json.RawMessage
		if err := json.Unmarshal(rawMeme, &meme); err == nil {
			sess.MemeAccount = firstString(meme, "nickname", "username", "account", "uid")
			sess.MemePassword = firstString(meme, "password", "passwd", "pwd")
		}
	}

	if rawDevs, ok := data["devices"]; ok {
		sess.Devices = parseDevices(rawDevs)
		for _, d := range sess.Devices {
			if d.VIP != "" {
				sess.NASVIP = d.VIP
				break
			}
		}
	}

	if sess.MemeAccount == "" || sess.MemePassword == "" {
		return sess, fmt.Errorf("oauth succeeded but response did not include memenet credentials (keys=%v)", mapKeys(data))
	}
	return sess, nil
}

// RefreshResult holds the rotated tokens from /api/v1/user/refresh/token.
type RefreshResult struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    int64
	ExpiresAt    time.Time
}

// Refresh rotates Lenovo cloud access_token and refresh_token.
func (c *Client) Refresh(ctx context.Context, refreshToken string) (*RefreshResult, error) {
	if refreshToken == "" {
		return nil, errors.New("empty refresh token")
	}
	form := url.Values{}
	form.Set("token", refreshToken)

	endpoint := c.centerURL() + "/api/v1/user/refresh/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	body, err := c.doJSON(req)
	if err != nil {
		return nil, err
	}

	var data map[string]json.RawMessage
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("decode refresh data: %w", err)
	}

	now := time.Now().UTC()
	res := &RefreshResult{
		AccessToken:  jsonString(data["access_token"]),
		RefreshToken: jsonString(data["refresh_token"]),
		ExpiresIn:    firstInt64(data, "at_expired", "at_expire", "at_expires", "expires_in"),
	}
	if res.RefreshToken == "" {
		res.RefreshToken = refreshToken
	}
	if res.ExpiresIn > 0 {
		res.ExpiresAt = now.Add(time.Duration(res.ExpiresIn) * time.Second)
	}
	if res.AccessToken == "" {
		return nil, fmt.Errorf("refresh succeeded without access_token (keys=%v)", mapKeys(data))
	}
	return res, nil
}

// ListDevices queries GET /api/v1/user/devices?token=<accessToken>.
func (c *Client) ListDevices(ctx context.Context, accessToken string) ([]Device, error) {
	if accessToken == "" {
		return nil, errors.New("empty access token")
	}
	q := url.Values{}
	q.Set("token", accessToken)
	endpoint := c.centerURL() + "/api/v1/user/devices?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	body, err := c.doJSON(req)
	if err != nil {
		return nil, err
	}
	return parseDevices(body), nil
}

func (c *Client) doJSON(req *http.Request) (json.RawMessage, error) {
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode response JSON: %w (body=%s)", err, strings.TrimSpace(string(raw)))
	}
	if !env.Result {
		if env.Error != nil {
			return nil, fmt.Errorf("lenovo API error %d: %s", env.Error.Code, env.Error.Msg)
		}
		return nil, fmt.Errorf("lenovo API returned result=false: %s", strings.TrimSpace(string(raw)))
	}
	return env.Data, nil
}

// SaveSession atomically writes a Session to disk with 0600 permissions.
func SaveSession(path string, s *Session) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoadSession reads a Session JSON file from disk.
func LoadSession(path string) (*Session, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s Session
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// InteractiveLoginOpts configures interactive browser + paste OAuth login.
type InteractiveLoginOpts struct {
	CallbackURL string // Passport redirect URL, defaults to DefaultCallbackURL (https://lestore.lenovo.com/favicon.ico)
	DeviceUUID  string // optional persistent device UUID
	PromptOut   io.Writer
	Stdin       io.Reader
}

// InteractiveLogin prints the Lenovo Passport login URL (redirecting to a static
// lestore.lenovo.com endpoint that preserves ?lenovoid.wust=... in the browser
// address bar without JS redirection), reads the pasted callback URL or wust code
// from Stdin, and exchanges it for Lenovo tokens + MemeNet VPN credentials.
func (c *Client) InteractiveLogin(ctx context.Context, opts InteractiveLoginOpts) (*Session, error) {
	out := opts.PromptOut
	if out == nil {
		out = os.Stderr
	}
	in := opts.Stdin
	if in == nil {
		in = os.Stdin
	}
	cbURL := opts.CallbackURL
	if cbURL == "" {
		cbURL = DefaultCallbackURL
	}

	loginURL := LoginURL(cbURL)
	fmt.Fprintf(out, "\n1. Open this URL in your browser and sign in with your Lenovo ID:\n\n  %s\n\n", loginURL)
	fmt.Fprintf(out, "2. After sign-in you will land on a nearly blank page showing only a small icon. This is expected:\n"+
		"   Lenovo only returns to its own site, and that address keeps the sign-in code visible. It looks like:\n\n"+
		"  %s?lenovoid.wust=...\n\n", cbURL)
	fmt.Fprintf(out, "3. Copy the full address from the browser's address bar and paste it here. It contains a sign-in code,\n"+
		"   so do not share it:\n> ")

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(in)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			wust, err := ExtractWust(line)
			if err != nil {
				fmt.Fprintf(out, "Could not find lenovoid.wust in input (%v). Paste the full redirected URL:\n> ", err)
				continue
			}
			codeCh <- wust
			return
		}
		if err := sc.Err(); err != nil {
			errCh <- err
		} else {
			errCh <- errors.New("stdin closed before receiving callback URL")
		}
	}()

	var wust string
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-errCh:
		return nil, err
	case wust = <-codeCh:
	}

	sess, err := c.ExchangeCode(ctx, wust, opts.DeviceUUID)
	if err != nil {
		return nil, err
	}
	if len(sess.Devices) == 0 && sess.AccessToken != "" {
		if devs, derr := c.ListDevices(ctx, sess.AccessToken); derr == nil && len(devs) > 0 {
			sess.Devices = devs
			for _, d := range devs {
				if d.VIP != "" {
					sess.NASVIP = d.VIP
					break
				}
			}
		}
	}
	return sess, nil
}

// StartAutoRefresh runs a background goroutine that periodically rotates the
// Lenovo access_token/refresh_token before expiry and persists the updated
// session to statePath (when non-empty).
func (c *Client) StartAutoRefresh(ctx context.Context, sess *Session, statePath string, logf func(string, ...any)) {
	if sess == nil || sess.RefreshToken == "" {
		return
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	go func() {
		const (
			minWait     = 5 * time.Minute
			defaultWait = 6 * time.Hour
			retryWait   = 10 * time.Minute
		)
		for {
			wait := nextRefreshDelay(sess, defaultWait, minWait)
			logf("lenovo token auto-refresh scheduled in %s", wait.Round(time.Second))
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			res, err := c.Refresh(rctx, sess.RefreshToken)
			cancel()
			if err != nil {
				logf("lenovo token refresh failed (will retry in %s): %v", retryWait, err)
				rt := time.NewTimer(retryWait)
				select {
				case <-ctx.Done():
					rt.Stop()
					return
				case <-rt.C:
				}
				continue
			}

			sess.AccessToken = res.AccessToken
			sess.RefreshToken = res.RefreshToken
			sess.ExpiresIn = res.ExpiresIn
			sess.ExpiresAt = res.ExpiresAt
			sess.UpdatedAt = time.Now().UTC()

			if statePath != "" {
				if err := SaveSession(statePath, sess); err != nil {
					logf("lenovo token rotated but failed to save %s: %v", statePath, err)
				} else {
					logf("lenovo token rotated and saved to %s (expires_in=%ds)", statePath, res.ExpiresIn)
				}
			} else {
				logf("lenovo token rotated in memory (expires_in=%ds)", res.ExpiresIn)
			}
		}
	}()
}

func nextRefreshDelay(sess *Session, defaultWait, minWait time.Duration) time.Duration {
	if !sess.ExpiresAt.IsZero() {
		rem := time.Until(sess.ExpiresAt)
		if rem <= minWait {
			return time.Second
		}
		// Refresh at 75% of remaining lifetime, capped at 12h.
		d := rem * 3 / 4
		if d > 12*time.Hour {
			d = 12 * time.Hour
		}
		if d < minWait {
			return minWait
		}
		return d
	}
	if sess.ExpiresIn > 0 {
		d := time.Duration(sess.ExpiresIn) * time.Second * 3 / 4
		if d > 12*time.Hour {
			d = 12 * time.Hour
		}
		if d < minWait {
			return minWait
		}
		return d
	}
	return defaultWait
}

func parseDevices(raw json.RawMessage) []Device {
	var arr []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		// Sometimes wrapped as {"devices":[...]} or {"list":[...]}
		var obj map[string]json.RawMessage
		if err2 := json.Unmarshal(raw, &obj); err2 == nil {
			for _, k := range []string{"devices", "list", "items"} {
				if sub, ok := obj[k]; ok {
					_ = json.Unmarshal(sub, &arr)
					if len(arr) > 0 {
						break
					}
				}
			}
		}
	}
	out := make([]Device, 0, len(arr))
	for _, m := range arr {
		// Unwrap nested "device" sub-object if present (returned by /api/v1/user/devices).
		var sub map[string]json.RawMessage
		if rawSub, ok := m["device"]; ok {
			_ = json.Unmarshal(rawSub, &sub)
		}
		d := Device{
			SN:      firstString(m, "sn", "device_sn", "id"),
			Name:    firstString(m, "name", "alias", "device_name", "nickname"),
			Model:   firstString(m, "model", "device_model", "type"),
			VIP:     firstString(m, "vip", "vpn_ip", "sdvn_ip", "meme_ip", "virtual_ip"),
			LocalIP: firstString(m, "local_ip", "lan_ip", "ip"),
			Domain:  firstString(m, "domain", "host"),
		}
		if sub != nil {
			if d.SN == "" {
				d.SN = firstString(sub, "sn", "device_sn", "id")
			}
			if d.Name == "" {
				d.Name = firstString(sub, "name", "alias", "device_name")
			}
			if d.Model == "" {
				d.Model = firstString(sub, "model", "device_model", "product")
			}
			if d.VIP == "" {
				d.VIP = firstString(sub, "vip", "vpn_ip", "sdvn_ip", "meme_ip", "virtual_ip")
			}
			if d.LocalIP == "" {
				d.LocalIP = firstString(sub, "local_ip", "lan_ip", "ip")
			}
			if d.Domain == "" {
				d.Domain = firstString(sub, "domain", "host")
			}
		}
		if rawOn, ok := m["online"]; ok {
			var b bool
			if err := json.Unmarshal(rawOn, &b); err == nil {
				d.Online = b
			} else if n := jsonInt64(rawOn); n != 0 {
				d.Online = true
			}
		}
		if d.SN != "" || d.Name != "" || d.VIP != "" || d.Domain != "" {
			out = append(out, d)
		}
	}
	return out
}

func jsonString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err == nil {
		return n.String()
	}
	return ""
}

func jsonInt64(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return int64(f)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		var v int64
		_, _ = fmt.Sscanf(s, "%d", &v)
		return v
	}
	return 0
}

func firstString(m map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		if v := jsonString(m[k]); v != "" {
			return v
		}
	}
	return ""
}

func firstInt64(m map[string]json.RawMessage, keys ...string) int64 {
	for _, k := range keys {
		if v := jsonInt64(m[k]); v > 0 {
			return v
		}
	}
	return 0
}

func mapKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
