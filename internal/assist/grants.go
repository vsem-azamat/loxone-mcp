package assist

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Kinds of grants.
const (
	grantRefresh = "google_refresh" // held by Google, does not expire
	grantAccess  = "google_access"  // held by Google, short-lived
	grantSiri    = "siri"           // a personal key in someone's shortcuts, does not expire
)

const (
	accessTTL = time.Hour
	// maxSiriKeys bounds the keys of one person.
	maxSiriKeys = 10
)

// grant is one issued token. The file holds only the token's hash.
type grant struct {
	Kind    string    `json:"kind"`
	Email   string    `json:"email"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires,omitzero"`
}

// grants keeps the issued tokens in a file, keyed by hash.
type grants struct {
	path string
	now  func() time.Time

	mu  sync.Mutex
	all map[string]grant
}

func randomToken() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func openGrants(path string, now func() time.Time) (*grants, error) {
	g := &grants{path: path, now: now, all: map[string]grant{}}
	b, err := os.ReadFile(path) //nolint:gosec // the state directory is configuration
	if errors.Is(err, os.ErrNotExist) {
		return g, nil
	}
	if err != nil {
		return nil, fmt.Errorf("grants: %w", err)
	}
	if err := json.Unmarshal(b, &g.all); err != nil {
		return nil, fmt.Errorf("grants: %s is not readable: %w", path, err)
	}
	return g, nil
}

// update changes the grants and saves them; when saving fails nothing is changed.
func (g *grants) update(change func(all map[string]grant)) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	next := make(map[string]grant, len(g.all))
	for h, v := range g.all {
		if v.Expires.IsZero() || g.now().Before(v.Expires) {
			next[h] = v
		}
	}
	change(next)
	b, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("grants: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(g.path), ".grants-*") // created with mode 0600
	if err != nil {
		return fmt.Errorf("grants: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return fmt.Errorf("grants: %w", err)
	}
	if err := os.Rename(tmp.Name(), g.path); err != nil {
		return fmt.Errorf("grants: %w", err)
	}
	g.all = next
	return nil
}

// issueSiri issues a Siri key.
func (g *grants) issueSiri(email string) (string, error) {
	key := randomToken()
	return key, g.update(func(all map[string]grant) {
		all[hashToken(key)] = grant{Kind: grantSiri, Email: email, Created: g.now().UTC()}
	})
}

// link issues the two tokens of a new Google Home link.
func (g *grants) link(email string) (refresh, access string, err error) {
	refresh, access = randomToken(), randomToken()
	return refresh, access, g.update(func(all map[string]grant) {
		now := g.now().UTC()
		all[hashToken(refresh)] = grant{Kind: grantRefresh, Email: email, Created: now}
		all[hashToken(access)] = grant{Kind: grantAccess, Email: email, Created: now, Expires: now.Add(accessTTL)}
	})
}

var errUnknownToken = errors.New("unknown or revoked token")

// refresh issues an access token for a refresh token. Both happen in one step, so a token that is
// being revoked cannot issue one more.
func (g *grants) refresh(token string, allowed func(email string) bool) (string, error) {
	access, found := randomToken(), false
	err := g.update(func(all map[string]grant) {
		v, ok := all[hashToken(token)]
		if found = ok && v.Kind == grantRefresh && allowed(v.Email); found {
			now := g.now().UTC()
			all[hashToken(access)] = grant{Kind: grantAccess, Email: v.Email, Created: now, Expires: now.Add(accessTTL)}
		}
	})
	if err != nil {
		return "", err
	}
	if !found {
		return "", errUnknownToken
	}
	return access, nil
}

// keepOnly deletes the grants of everyone who is not allowed.
func (g *grants) keepOnly(allowed func(email string) bool) error {
	g.mu.Lock()
	stale := false
	for _, v := range g.all {
		stale = stale || !allowed(v.Email)
	}
	g.mu.Unlock()
	if !stale {
		return nil
	}
	return g.update(func(all map[string]grant) {
		for h, v := range all {
			if !allowed(v.Email) {
				delete(all, h)
			}
		}
	})
}

// lookup returns whose token it is; ok is false for an unknown, expired or wrong-kind token.
func (g *grants) lookup(kind, token string) (email string, ok bool) {
	if token == "" {
		return "", false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	v, found := g.all[hashToken(token)]
	if !found || v.Kind != kind || (!v.Expires.IsZero() && !g.now().Before(v.Expires)) {
		return "", false
	}
	return v.Email, true
}

// revoke deletes a person's grants of the given kinds and returns how many there were.
func (g *grants) revoke(email string, kinds ...string) (int, error) {
	n := 0
	err := g.update(func(all map[string]grant) {
		for h, v := range all {
			for _, k := range kinds {
				if v.Email == email && v.Kind == k {
					delete(all, h)
					n++
				}
			}
		}
	})
	return n, err
}

func (g *grants) count(kind, email string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, v := range g.all {
		if v.Kind == kind && v.Email == email {
			n++
		}
	}
	return n
}
