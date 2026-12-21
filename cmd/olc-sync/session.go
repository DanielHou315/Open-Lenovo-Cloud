package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/DanielHou315/open-lenovo-cloud/internal/lenovo"
)

var errLogin = errors.New("sign-in needed: run `olc-sync login`")

func sessionFile(data string) string { return filepath.Join(data, "session.json") }

// machineID returns the permanent identity of this installation. A new one would
// take another device slot of the Lenovo account, so it outlives every login.
func machineID(data string) (string, error) {
	file := filepath.Join(data, "machine-id")
	b, err := os.ReadFile(file)
	if err == nil {
		if id := strings.TrimSpace(string(b)); len(id) == 32 {
			return id, nil
		}
		return "", fmt.Errorf("%s is damaged; restore it instead of deleting it", file)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	var r [16]byte
	_, _ = rand.Read(r[:])
	id := hex.EncodeToString(r[:])
	return id, os.WriteFile(file, []byte(id+"\n"), 0o600)
}

// tokens hands out the Lenovo access token and keeps it fresh on disk.
type tokens struct {
	file string
	lc   *lenovo.Client

	mu   sync.Mutex
	last string // token most recently handed out
}

func (t *tokens) load() (*lenovo.Session, error) {
	s, err := lenovo.LoadSession(t.file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errLogin
	}
	return s, err
}

func (t *tokens) get(ctx context.Context, rejected bool) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s, err := t.load()
	if err != nil {
		return "", err
	}
	usable := s.AccessToken != "" && (s.ExpiresAt.IsZero() || time.Until(s.ExpiresAt) > time.Minute)
	if rejected && s.AccessToken == t.last { // unless `login` has just replaced it
		usable = false
	}
	if !usable {
		if err := t.refresh(ctx, s); err != nil {
			return "", err
		}
	}
	t.last = s.AccessToken
	return t.last, nil
}

func (t *tokens) refresh(ctx context.Context, s *lenovo.Session) error {
	if s.RefreshToken == "" {
		return errLogin
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := t.lc.Refresh(ctx, s.RefreshToken)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			return fmt.Errorf("refresh Lenovo token: %w", err)
		}
		return fmt.Errorf("%w (%v)", errLogin, err)
	}
	s.AccessToken, s.RefreshToken = res.AccessToken, res.RefreshToken
	s.ExpiresIn, s.ExpiresAt, s.UpdatedAt = res.ExpiresIn, res.ExpiresAt, time.Now().UTC()
	return lenovo.SaveSession(t.file, s)
}

// keepFresh renews the token well before it runs out, so that a long outage does
// not end in a new sign-in.
func (t *tokens) keepFresh(ctx context.Context) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s, err := t.load()
	if err != nil || s.RefreshToken == "" {
		return
	}
	after := 6 * time.Hour
	if s.ExpiresIn > 0 {
		after = min(time.Duration(s.ExpiresIn)*time.Second*3/4, 12*time.Hour)
	}
	if time.Since(s.UpdatedAt) < after {
		return
	}
	if err := t.refresh(ctx, s); err != nil {
		log.Printf("token renewal: %v", err)
	}
}
