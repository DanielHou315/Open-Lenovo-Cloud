package lenovo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSignVector(t *testing.T) {
	got := Sign("101234", DefaultAppID, DefaultAppKey)
	want := "0bdf1e50bc6b30f91bf382b50192b5ecee957e1f654d19cbebe51803277d137e"
	if got != want {
		t.Fatalf("Sign mismatch: got %s, want %s", got, want)
	}
}

func TestExtractWust(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"MYCODE123", "MYCODE123"},
		{"http://127.0.0.1:18923/cb?lenovoid.wust=WUST_TOKEN_ABC&foo=bar", "WUST_TOKEN_ABC"},
		{"https://example.com/cb?code=ALT_CODE", "ALT_CODE"},
		{"?lenovoid.wust=QUERY_ONLY", "QUERY_ONLY"},
	}
	for _, tc := range cases {
		got, err := ExtractWust(tc.in)
		if err != nil {
			t.Fatalf("ExtractWust(%q) error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("ExtractWust(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestExchangeRefreshAndDevices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oneserver/api/v2/oauth/lenovo":
			q := r.URL.Query()
			if q.Get("code") != "TEST_WUST" {
				t.Errorf("unexpected code=%q", q.Get("code"))
			}
			wantSign := Sign(q.Get("nonce"), q.Get("appid"), DefaultAppKey)
			if q.Get("sign") != wantSign {
				t.Errorf("bad sign: got %q want %q", q.Get("sign"), wantSign)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": true,
				"data": map[string]any{
					"uid":           "10001",
					"nickname":      "alice",
					"access_token":  "AT_1",
					"refresh_token": "RT_1",
					"at_expired":    7200,
					"memenet": map[string]any{
						"nickname": "999888777",
						"password": "secret-meme-password",
					},
					"devices": []map[string]any{
						{"sn": "SN123", "name": "HomeNAS", "vip": "25.10.20.30", "online": true},
					},
				},
			})

		case "/oneserver/api/v1/user/refresh/token":
			if r.Method != http.MethodPost {
				t.Errorf("refresh expected POST, got %s", r.Method)
			}
			if err := r.ParseForm(); err != nil {
				t.Fatalf("parse form: %v", err)
			}
			if r.FormValue("token") != "RT_1" {
				t.Errorf("unexpected refresh token=%q", r.FormValue("token"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": true,
				"data": map[string]any{
					"access_token":  "AT_2",
					"refresh_token": "RT_2",
					"at_expired":    3600,
				},
			})

		case "/oneserver/api/v1/user/devices":
			if r.URL.Query().Get("token") != "AT_2" {
				t.Errorf("unexpected devices token=%q", r.URL.Query().Get("token"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": true,
				"data": []map[string]any{
					{"sn": "SN123", "name": "HomeNAS", "vip": "25.10.20.30", "online": 1},
				},
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cl := NewClient()
	cl.CenterURL = srv.URL + "/oneserver"

	ctx := context.Background()
	sess, err := cl.ExchangeCode(ctx, "http://127.0.0.1:18923/cb?lenovoid.wust=TEST_WUST", "uuid-1")
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if sess.MemeAccount != "999888777" || sess.MemePassword != "secret-meme-password" {
		t.Fatalf("unexpected meme creds: %+v", sess)
	}
	if sess.NASVIP != "25.10.20.30" || sess.AccessToken != "AT_1" || sess.RefreshToken != "RT_1" {
		t.Fatalf("unexpected session: %+v", sess)
	}

	ref, err := cl.Refresh(ctx, sess.RefreshToken)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if ref.AccessToken != "AT_2" || ref.RefreshToken != "RT_2" || ref.ExpiresIn != 3600 {
		t.Fatalf("unexpected refresh result: %+v", ref)
	}

	devs, err := cl.ListDevices(ctx, ref.AccessToken)
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	if len(devs) != 1 || devs[0].VIP != "25.10.20.30" || !devs[0].Online {
		t.Fatalf("unexpected devices: %+v", devs)
	}

	// Verify SaveSession / LoadSession permissions and round-trip.
	statePath := filepath.Join(t.TempDir(), "session.json")
	if err := SaveSession(statePath, sess); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	st, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("stat state file: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode = %o, want 0600", st.Mode().Perm())
	}
	loaded, err := LoadSession(statePath)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if loaded.MemeAccount != sess.MemeAccount || loaded.MemePassword != sess.MemePassword {
		t.Fatalf("loaded mismatch: %+v", loaded)
	}

	// Verify LoginURL shape.
	u := LoginURL("http://127.0.0.1:18923/cb")
	if !strings.Contains(u, "passport.lenovo.com") || !strings.Contains(u, "com.lenovo.smartpan") {
		t.Fatalf("unexpected LoginURL: %s", u)
	}
	_ = time.Now()
}
