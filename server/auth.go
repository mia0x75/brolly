package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/mia0x75/brolly/auth"
	"github.com/mia0x75/brolly/config"
	"golang.org/x/time/rate"
)

const (
	sessionTTL       = 7 * 24 * time.Hour
	sessionTokenSize = 32
	maxSessions      = 128
	loginBodyLimit   = 8 * 1024
	loginBurst       = 5
	globalLoginBurst = 20
	loginReadBurst   = 2 * globalLoginBurst
	maxLoginClients  = 1024
	pageCookieName   = "__Host-brolly_session"
)

type authSession struct {
	expiresAt time.Time
	browser   bool
}

type authService struct {
	mu                sync.Mutex
	credentials       config.Auth
	load              func() (config.Auth, error)
	sessions          map[[sha256.Size]byte]authSession
	loginLimit        loginLimiters
	globalLoginLimit  *rate.Limiter
	loginReadLimit    *rate.Limiter
	trustedReadLimit  *rate.Limiter
	statusLimit       loginLimiters
	globalStatusLimit *rate.Limiter
	loginSlots        chan struct{}
}

// loginLimiters bounds login attempts per client, so one host cannot lock out the administrator.
type loginLimiters struct {
	mu      sync.Mutex
	buckets map[string]*rate.Limiter
}

func (l *loginLimiters) allow(client string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if limiter, ok := l.buckets[client]; ok {
		return limiter.Allow()
	}
	if len(l.buckets) >= maxLoginClients {
		// Evict one entry: dropping an attacker's bucket is harmless, and dropping
		// the administrator's only restores the same burst.
		for key := range l.buckets {
			delete(l.buckets, key)

			break
		}
	}
	limiter := rate.NewLimiter(rate.Every(time.Second), loginBurst)
	l.buckets[client] = limiter

	return limiter.Allow()
}

// clientKey identifies the connecting host. Forwarded headers are ignored: they are
// spoofable and the management listener has no proxy support, so a reverse proxy
// makes all clients share one budget.
func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}

	return host
}

func newAuthService(cfg *config.Config) *authService {
	return &authService{
		credentials:       cfg.Auth,
		load:              cfg.ReadAuth,
		sessions:          make(map[[sha256.Size]byte]authSession),
		loginLimit:        loginLimiters{buckets: make(map[string]*rate.Limiter)},
		globalLoginLimit:  rate.NewLimiter(rate.Every(time.Second), globalLoginBurst),
		loginReadLimit:    rate.NewLimiter(rate.Every(time.Second), loginReadBurst),
		trustedReadLimit:  rate.NewLimiter(rate.Every(time.Second), loginReadBurst),
		statusLimit:       loginLimiters{buckets: make(map[string]*rate.Limiter)},
		globalStatusLimit: rate.NewLimiter(rate.Every(time.Second), globalLoginBurst),
		// A global cap bounds concurrent Argon2 hashes (64 MiB each).
		loginSlots: make(chan struct{}, 2),
	}
}

// currentLocked serializes credential reads with session updates so an older read cannot undo a reset.
func (a *authService) currentLocked() (config.Auth, error) {
	credentials, err := a.load()
	if err != nil {
		clear(a.sessions)

		return config.Auth{}, err
	}
	if a.credentials.IsEnabled() && !credentials.IsEnabled() {
		clear(a.sessions)

		return config.Auth{}, errors.New("authentication cannot be disabled without restarting the server")
	}
	if credentials.Username != a.credentials.Username || credentials.PasswordHash != a.credentials.PasswordHash {
		clear(a.sessions)
	}
	a.credentials = credentials

	return credentials, nil
}

func (a *authService) current() (config.Auth, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.currentLocked()
}

func (a *authService) validSession(token string, browser bool) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	key := sha256.Sum256([]byte(token))
	if a.credentials.IsEnabled() {
		if session, known := a.sessions[key]; !known || session.browser != browser ||
			len(token) != base64.RawURLEncoding.EncodedLen(sessionTokenSize) {
			return false, nil
		}
	}

	credentials, err := a.currentLocked()
	if err != nil {
		return false, err
	}
	if !credentials.IsEnabled() {
		return true, nil
	}
	if len(token) != base64.RawURLEncoding.EncodedLen(sessionTokenSize) {
		return false, nil
	}

	session, ok := a.sessions[key]
	if !ok || session.browser != browser || !time.Now().Before(session.expiresAt) {
		delete(a.sessions, key)

		return false, nil
	}

	return true, nil
}

func (a *authService) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
		if !sameOrigin(r) {
			http.Error(w, "cross-origin management requests are not allowed", http.StatusForbidden)

			return
		}
		if isPublicManagementPath(r) {
			next.ServeHTTP(w, r)

			return
		}

		token, browser := requestSession(r)
		isAPI := isManagementAPI(r.URL.Path)
		valid, err := a.validSession(token, browser)
		if err != nil {
			logger().ErrorContext(r.Context(), "authentication configuration unavailable", "error", err)
			http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)

			return
		}
		if !valid {
			if !isAPI && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
				// This rejection may arrive after a newer login has replaced the shared cookie.
				http.Redirect(w, r, "/login/", http.StatusSeeOther)
			} else {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "invalid credentials", http.StatusUnauthorized)
			}

			return
		}
		if browser && token != "" && isAPI && !validBrowserRequest(r) {
			http.Error(w, "missing browser request header", http.StatusForbidden)

			return
		}
		next.ServeHTTP(w, r)
	})
}

func isManagementAPI(path string) bool {
	return path == "/api" || strings.HasPrefix(path, "/api/") ||
		path == "/debug" || strings.HasPrefix(path, "/debug/") || path == "/metrics"
}

func isPublicManagementPath(r *http.Request) bool {
	if r.URL.Path == "/api/login" {
		return r.Method == http.MethodGet || r.Method == http.MethodPost
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if path.Clean(r.URL.Path) != strings.TrimSuffix(r.URL.Path, "/") {
		return false
	}

	return r.URL.Path == "/login" || r.URL.Path == "/login/" || r.URL.Path == "/login/index.html" ||
		r.URL.Path == "/icon" || r.URL.Path == "/icon.png" || strings.HasPrefix(r.URL.Path, "/_next/static/")
}

func bearerToken(r *http.Request) string {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return ""
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.ContainsAny(token, " \t\r\n") {
		return ""
	}

	return token
}

func requestSession(r *http.Request) (token string, browser bool) {
	if len(r.Header.Values("Authorization")) != 0 {
		return bearerToken(r), false
	}
	found := false
	for _, cookie := range r.Cookies() {
		if cookie.Name == pageCookieName {
			if found {
				return "", true
			}
			found = true
			token = cookie.Value
		}
	}

	return token, true
}

func validBrowserRequest(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return true
	}
	// Cross-origin forms cannot set this header; CORS never authorizes management requests.
	values := r.Header.Values("X-Brolly-Csrf")

	return len(values) == 1 && values[0] == "1"
}

func sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" || site == "same-site" {
		return false
	}
	if len(r.Header.Values("Origin")) > 1 {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // CLI clients do not send Origin and still need a Bearer token.
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}

	return parsed.Scheme == "https" && parsed.Host == r.Host && parsed.User == nil &&
		parsed.Path == "" && parsed.RawQuery == "" && parsed.Fragment == ""
}

func setPageCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: pageCookieName, Value: token, Path: "/",
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
}

func (a *authService) loginStatus(w http.ResponseWriter, r *http.Request) {
	token, browser := requestSession(r)
	// Only a live server-side session can bypass the anonymous configuration-read budget.
	a.mu.Lock()
	session := a.sessions[sha256.Sum256([]byte(token))]
	known := browser && session.browser && len(token) == base64.RawURLEncoding.EncodedLen(sessionTokenSize) &&
		time.Now().Before(session.expiresAt)
	a.mu.Unlock()
	if !a.statusLimit.allow(clientKey(r)) || (!known && !a.globalStatusLimit.Allow()) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many status requests", http.StatusTooManyRequests)

		return
	}
	credentials, err := a.current()
	if err != nil {
		http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)

		return
	}
	status := struct {
		Enabled       bool `json:"enabled"`
		Authenticated bool `json:"authenticated"`
	}{Enabled: credentials.IsEnabled()}
	if status.Enabled && known {
		valid, err := a.validSession(token, true)
		if err != nil {
			http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)

			return
		}
		status.Authenticated = valid
	}
	writeJSON(w, status)
}

func (a *authService) login(w http.ResponseWriter, r *http.Request) {
	mode := r.Header.Values("X-Brolly-Session")
	if len(mode) > 1 || (len(mode) == 1 && mode[0] != "cookie") {
		http.Error(w, "invalid session mode", http.StatusBadRequest)

		return
	}
	browser := len(mode) == 1
	if browser && !validBrowserRequest(r) {
		http.Error(w, "missing browser request header", http.StatusForbidden)

		return
	}
	a.authenticate(w, r, browser)
}

func (a *authService) allowLoginRead(ip net.IP) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	// Cached trust selects only a bounded read budget; fresh configuration decides the exemption.
	if a.credentials.IsTrustedIP(ip) {
		return a.trustedReadLimit.Allow()
	}

	return a.loginReadLimit.Allow()
}

func (a *authService) authenticate(w http.ResponseWriter, r *http.Request, browser bool) {
	client := clientKey(r)
	if !a.loginLimit.allow(client) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many login attempts", http.StatusTooManyRequests)

		return
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != jsonContentType {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)

		return
	}
	var request struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, loginBodyLimit))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		http.Error(w, "invalid login request", http.StatusBadRequest)

		return
	}

	peerIP, _ := netip.ParseAddr(client)
	if !a.allowLoginRead(net.IP(peerIP.AsSlice())) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many login attempts", http.StatusTooManyRequests)

		return
	}
	credentials, err := a.current()
	if err != nil {
		http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)

		return
	}
	// AsSlice omits the IPv6 zone; keep it in client for per-IP limits.
	if !credentials.IsTrustedIP(net.IP(peerIP.AsSlice())) && !a.globalLoginLimit.Allow() {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many login attempts", http.StatusTooManyRequests)

		return
	}
	// Slow request bodies must not occupy password verification slots.
	select {
	case a.loginSlots <- struct{}{}:
		defer func() { <-a.loginSlots }()
	default:
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many login attempts", http.StatusTooManyRequests)

		return
	}
	// Always verify the password, including for the wrong username.
	passwordOK := auth.VerifyPassword(credentials.PasswordHash, []byte(request.Password))
	if !credentials.IsEnabled() || !passwordOK || request.Username != credentials.Username {
		http.Error(w, "invalid credentials", http.StatusUnauthorized)

		return
	}
	a.startSession(w, credentials, browser)
}

func (a *authService) startSession(w http.ResponseWriter, credentials config.Auth, browser bool) {
	a.mu.Lock()
	current, err := a.currentLocked()
	credentialsChanged := current.Username != credentials.Username || current.PasswordHash != credentials.PasswordHash
	if err != nil {
		a.mu.Unlock()
		http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)

		return
	}
	if credentialsChanged {
		a.mu.Unlock()
		http.Error(w, "invalid credentials", http.StatusUnauthorized)

		return
	}
	now := time.Now()
	for key, session := range a.sessions {
		if !now.Before(session.expiresAt) {
			delete(a.sessions, key)
		}
	}
	if len(a.sessions) >= maxSessions {
		a.mu.Unlock()
		http.Error(w, "too many active sessions", http.StatusTooManyRequests)

		return
	}
	var random [sessionTokenSize]byte
	if _, err := rand.Read(random[:]); err != nil {
		a.mu.Unlock()
		http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)

		return
	}
	token := base64.RawURLEncoding.EncodeToString(random[:])
	expiresAt := now.Add(sessionTTL)
	a.sessions[sha256.Sum256([]byte(token))] = authSession{expiresAt: expiresAt, browser: browser}
	a.mu.Unlock()
	if browser {
		setPageCookie(w, token)
		w.WriteHeader(http.StatusNoContent)

		return
	}
	writeJSON(w, struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expiresAt"`
	}{Token: token, ExpiresAt: expiresAt})
}

func (a *authService) logout(w http.ResponseWriter, r *http.Request) {
	token, _ := requestSession(r)
	a.mu.Lock()
	delete(a.sessions, sha256.Sum256([]byte(token)))
	a.mu.Unlock()
	// A delayed logout response must not clear a newer login's shared cookie.
	w.WriteHeader(http.StatusNoContent)
}
