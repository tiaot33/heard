package web

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	AudioSessionCookieName        = "heard_audio_session"
	audioSessionCookiePath        = "/api/v1/"
	defaultAudioSessionMaxEntries = 64
	defaultAudioSessionTTL        = 24 * time.Hour
	audioSessionTokenBytes        = 32
	audioSessionIDBytes           = 16
)

type audioSessionEntry struct {
	id        string
	createdAt time.Time
	expiresAt time.Time
}

type AudioSessionStore struct {
	mu         sync.Mutex
	entries    map[[sha256.Size]byte]audioSessionEntry
	maxEntries int
	ttl        time.Duration
	now        func() time.Time
}

func NewAudioSessionStore(maxEntries int, ttl time.Duration) *AudioSessionStore {
	if maxEntries <= 0 {
		maxEntries = defaultAudioSessionMaxEntries
	}
	if ttl <= 0 {
		ttl = defaultAudioSessionTTL
	}
	return &AudioSessionStore{
		entries:    make(map[[sha256.Size]byte]audioSessionEntry),
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        func() time.Time { return time.Now().UTC() },
	}
}

func (s *AudioSessionStore) Mint() (token string, sessionID string, ttl time.Duration, err error) {
	var rawTok [audioSessionTokenBytes]byte
	if _, err := rand.Read(rawTok[:]); err != nil {
		return "", "", 0, err
	}
	var rawID [audioSessionIDBytes]byte
	if _, err := rand.Read(rawID[:]); err != nil {
		return "", "", 0, err
	}

	token = base64.RawURLEncoding.EncodeToString(rawTok[:])
	sessionID = base64.RawURLEncoding.EncodeToString(rawID[:])
	key := sha256.Sum256([]byte(token))

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	maps.DeleteFunc(s.entries, func(_ [sha256.Size]byte, e audioSessionEntry) bool {
		return !now.Before(e.expiresAt)
	})

	for len(s.entries) >= s.maxEntries {
		var (
			oldestKey   [sha256.Size]byte
			oldestEntry audioSessionEntry
			hasOldest   bool
		)
		for k, e := range s.entries {
			if !hasOldest || e.createdAt.Before(oldestEntry.createdAt) {
				oldestKey = k
				oldestEntry = e
				hasOldest = true
			}
		}
		if !hasOldest {
			break
		}
		delete(s.entries, oldestKey)
	}

	s.entries[key] = audioSessionEntry{
		id:        sessionID,
		createdAt: now,
		expiresAt: now.Add(s.ttl),
	}
	return token, sessionID, s.ttl, nil
}

func (s *AudioSessionStore) Validate(rawToken string) bool {
	if rawToken == "" {
		return false
	}
	key := sha256.Sum256([]byte(rawToken))

	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.entries[key]
	if !ok {
		return false
	}
	if !s.now().Before(entry.expiresAt) {
		delete(s.entries, key)
		return false
	}
	return true
}

func (s *AudioSessionStore) RevokeToken(rawToken string) {
	if rawToken == "" {
		return
	}
	key := sha256.Sum256([]byte(rawToken))
	s.mu.Lock()
	delete(s.entries, key)
	s.mu.Unlock()
}

func (s *AudioSessionStore) RevokeByID(sessionID string) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	maps.DeleteFunc(s.entries, func(_ [sha256.Size]byte, e audioSessionEntry) bool {
		return e.id == sessionID
	})
	s.mu.Unlock()
}

func (s *AudioSessionStore) RevokeAll() {
	s.mu.Lock()
	clear(s.entries)
	s.mu.Unlock()
}

func (s *AudioSessionStore) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	maps.DeleteFunc(s.entries, func(_ [sha256.Size]byte, e audioSessionEntry) bool {
		return !now.Before(e.expiresAt)
	})
	return len(s.entries)
}

func isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if !isTrustedProxyAddr(r.RemoteAddr) {
		return false
	}
	vals := r.Header.Values("X-Forwarded-Proto")
	if len(vals) == 0 {
		return false
	}
	raw := strings.Join(vals, ",")
	last := raw
	if _, after, ok := strings.CutLast(raw, ","); ok {
		last = after
	}
	return strings.EqualFold(strings.TrimSpace(last), "https")
}

var tailscaleCGNATPrefix = netip.MustParsePrefix("100.64.0.0/10")

func isTrustedProxyAddr(remoteAddr string) bool {
	host := strings.TrimSpace(remoteAddr)
	if host == "" {
		return false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsPrivate() || tailscaleCGNATPrefix.Contains(addr)
}

func setAudioSessionCookie(w http.ResponseWriter, r *http.Request, token string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name:     AudioSessionCookieName,
		Value:    token,
		Path:     audioSessionCookiePath,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   isHTTPSRequest(r),
		MaxAge:   int(ttl.Seconds()),
	})
}

func clearAudioSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     AudioSessionCookieName,
		Value:    "",
		Path:     audioSessionCookiePath,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   isHTTPSRequest(r),
		MaxAge:   -1,
	})
}
