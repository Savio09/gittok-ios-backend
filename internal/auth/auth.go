// Package auth verifies caller identity before protected request admission.
package auth

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	clerk "github.com/clerk/clerk-sdk-go/v2"
	clerkjwt "github.com/clerk/clerk-sdk-go/v2/jwt"
)

var (
	ErrInvalid     = errors.New("authentication required")
	ErrUnavailable = errors.New("authentication temporarily unavailable")
)

const (
	cacheTTL        = 5 * time.Minute
	refreshInterval = 5 * time.Second
	keyTimeout      = 3 * time.Second
	maxTokenBytes   = 16 << 10
	maxKeyBytes     = 64 << 10
	maxKeys         = 16
)

type Principal struct {
	ID   string
	Kind string
}
type principalKey struct{}

// WithPrincipal is for trusted server boundaries, never unverified request data.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok && p.ID != "" && len(p.ID) <= 512 && strings.IndexFunc(p.ID, unicode.IsControl) < 0
}

type Config struct {
	Issuer string
	// Audience is optional because ordinary Clerk session tokens have no aud.
	// When set, a matching aud is required; otherwise only absent aud is accepted.
	Audience          string
	AuthorizedParties []string
	// Native Clerk sessions can omit azp. Accepting them requires explicit policy.
	AllowMissingAuthorizedParty bool
	// OperatorToken is a separate server-only capability. Never ship it in an app.
	OperatorToken string
}

func (c Config) Enabled() bool { return c.Issuer != "" || c.OperatorToken != "" }
func (c Config) Validate() error {
	if c.OperatorToken != "" && (len(c.OperatorToken) < 32 || len(c.OperatorToken) > 1024 || strings.IndexFunc(c.OperatorToken, unicode.IsSpace) >= 0 || strings.IndexFunc(c.OperatorToken, unicode.IsControl) >= 0) {
		return errors.New("WALKTHROUGH_OPERATOR_TOKEN must contain 32 to 1024 non-whitespace characters")
	}
	if c.Issuer == "" {
		if c.Audience != "" || len(c.AuthorizedParties) > 0 || c.AllowMissingAuthorizedParty {
			return errors.New("Clerk claim policy requires CLERK_ISSUER")
		}
		return nil
	}
	if !validOrigin(c.Issuer) {
		return errors.New("CLERK_ISSUER must be an HTTPS origin without a trailing slash")
	}
	if len(c.Audience) > 256 || strings.IndexFunc(c.Audience, unicode.IsControl) >= 0 {
		return errors.New("CLERK_AUDIENCE is invalid")
	}
	if len(c.AuthorizedParties) > 16 {
		return errors.New("too many CLERK_AUTHORIZED_PARTIES")
	}
	for _, party := range c.AuthorizedParties {
		if !validOrigin(party) {
			return errors.New("CLERK_AUTHORIZED_PARTIES must contain HTTPS origins")
		}
	}
	if len(c.AuthorizedParties) == 0 && !c.AllowMissingAuthorizedParty {
		return errors.New("configure CLERK_AUTHORIZED_PARTIES or explicitly allow native sessions without azp")
	}
	return nil
}
func validOrigin(raw string) bool {
	u, e := url.Parse(raw)
	return e == nil && u.Scheme == "https" && u.Host != "" && u.Hostname() != "" && u.User == nil && u.Path == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.Opaque == ""
}

type Verifier struct {
	cfg                  Config
	client               *http.Client
	operatorHash         [32]byte
	now                  func() time.Time // cache clock; token lifetime is checked against wall time
	mu                   sync.Mutex
	keys                 map[string]*clerk.JSONWebKey
	expires, nextRefresh time.Time
	refreshDone          chan struct{}
	refreshFailed        bool
}

func New(cfg Config, client *http.Client) (*Verifier, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cfg.AuthorizedParties = slices.Clone(cfg.AuthorizedParties)
	if client == nil {
		client = &http.Client{}
	}
	bounded := *client
	bounded.Timeout = keyTimeout
	bounded.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Verifier{cfg: cfg, client: &bounded, operatorHash: sha256.Sum256([]byte(cfg.OperatorToken)), now: time.Now}, nil
}

// Verify delegates signature/claim decoding to Clerk's maintained SDK, using a
// fixed issuer-derived JWKS endpoint, never token-supplied jku/x5u URLs.
// https://clerk.com/docs/guides/sessions/verifying
// https://clerk.com/docs/guides/sessions/session-tokens
func (v *Verifier) Verify(ctx context.Context, token string) (Principal, error) {
	if ctx.Err() != nil {
		return Principal{}, ctx.Err()
	}
	if len(token) == 0 || len(token) > maxTokenBytes {
		return Principal{}, ErrInvalid
	}
	if v == nil {
		return Principal{}, ErrUnavailable
	}
	hash := sha256.Sum256([]byte(token))
	if v.cfg.OperatorToken != "" && subtle.ConstantTimeCompare(hash[:], v.operatorHash[:]) == 1 {
		return Principal{ID: "operator:local", Kind: "operator"}, nil
	}
	if v.cfg.Issuer == "" {
		if !v.cfg.Enabled() {
			return Principal{}, ErrUnavailable
		}
		return Principal{}, ErrInvalid
	}
	decoded, err := clerkjwt.Decode(ctx, &clerkjwt.DecodeParams{Token: token})
	if err != nil || decoded.KeyID == "" || len(decoded.KeyID) > 256 || decoded.Issuer != v.cfg.Issuer {
		return Principal{}, ErrInvalid
	}
	key, err := v.key(ctx, decoded.KeyID)
	if err != nil {
		return Principal{}, err
	}
	type sessionStatus struct {
		Status string `json:"sts"`
	}
	claims, err := clerkjwt.Verify(ctx, &clerkjwt.VerifyParams{
		Token: token, JWK: key, ProxyURL: &v.cfg.Issuer,
		AuthorizedPartyHandler: func(party string) bool {
			return (party == "" && v.cfg.AllowMissingAuthorizedParty) || slices.Contains(v.cfg.AuthorizedParties, party)
		},
		CustomClaimsConstructor: func(context.Context) any { return &sessionStatus{} },
	})
	if err != nil {
		return Principal{}, ErrInvalid
	}
	if claims.Issuer != v.cfg.Issuer || claims.Subject == "" || len(claims.Subject) > 256 || claims.SessionID == "" || claims.Expiry == nil || claims.NotBefore == nil || claims.IssuedAt == nil || *claims.Expiry <= time.Now().Unix() || *claims.Expiry <= *claims.IssuedAt || claims.Custom.(*sessionStatus).Status != "" && claims.Custom.(*sessionStatus).Status != "active" {
		return Principal{}, ErrInvalid
	}
	if v.cfg.Audience == "" && len(claims.Audience) > 0 || v.cfg.Audience != "" && !slices.Contains(claims.Audience, v.cfg.Audience) {
		return Principal{}, ErrInvalid
	}
	// Stable issuer-scoped identity prevents collisions when deployments change
	// Clerk instances; it avoids storing raw subject identifiers in job journals.
	identity := sha256.Sum256([]byte(claims.Issuer + "\x00" + claims.Subject))
	return Principal{ID: "clerk:" + hex.EncodeToString(identity[:]), Kind: "clerk"}, nil
}

func (v *Verifier) key(ctx context.Context, kid string) (*clerk.JSONWebKey, error) {
	for {
		v.mu.Lock()
		now := v.now()
		if key := v.keys[kid]; key != nil && now.Before(v.expires) {
			v.mu.Unlock()
			return key, nil
		}
		if v.refreshDone != nil {
			done := v.refreshDone
			v.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-done:
				continue
			}
		}
		if now.Before(v.nextRefresh) {
			unavailable := v.refreshFailed
			v.mu.Unlock()
			if unavailable {
				return nil, ErrUnavailable
			}
			return nil, ErrInvalid
		}
		v.refreshDone = make(chan struct{})
		done := v.refreshDone
		v.nextRefresh = now.Add(refreshInterval)
		v.mu.Unlock()
		// One bounded service-owned refresh survives a disconnected waiter. No
		// per-kid negative map: a storm of invented kids cannot grow cache memory.
		go v.refresh(done)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
		}
	}
}
func (v *Verifier) refresh(done chan struct{}) {
	keys, err := v.fetchKeys()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.refreshFailed = err != nil
	if err == nil {
		v.keys = keys
		v.expires = v.now().Add(cacheTTL)
	}
	v.refreshDone = nil
	close(done)
}
func (v *Verifier) fetchKeys() (map[string]*clerk.JSONWebKey, error) {
	ctx, cancel := context.WithTimeout(context.Background(), keyTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.Issuer+"/.well-known/jwks.json", nil)
	if err != nil {
		return nil, ErrUnavailable
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, ErrUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxKeyBytes+1))
	if err != nil || len(body) > maxKeyBytes {
		return nil, ErrUnavailable
	}
	var set clerk.JSONWebKeySet
	if json.Unmarshal(body, &set) != nil || len(set.Keys) == 0 || len(set.Keys) > maxKeys {
		return nil, ErrUnavailable
	}
	keys := make(map[string]*clerk.JSONWebKey, len(set.Keys))
	for _, key := range set.Keys {
		if key == nil || key.KeyID == "" || len(key.KeyID) > 256 || keys[key.KeyID] != nil || key.Algorithm != "RS256" || key.Use != "sig" {
			return nil, ErrUnavailable
		}
		rsaKey, ok := key.Key.(*rsa.PublicKey)
		if !ok || rsaKey.N.BitLen() < 2048 {
			return nil, ErrUnavailable
		}
		keys[key.KeyID] = key
	}
	return keys, nil
}

func extractBearer(r *http.Request) (token string, present bool, validFormat bool) {
	values := r.Header.Values("Authorization")
	if len(values) == 0 {
		return "", false, false
	}
	if len(values) != 1 {
		return "", true, false
	}
	parts := strings.Fields(values[0])
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", true, false
	}
	return parts[1], true, true
}

func writeAuthError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	status, code, message := http.StatusUnauthorized, "authentication_required", "Sign in to continue."
	if errors.Is(err, ErrUnavailable) {
		status, code, message = http.StatusServiceUnavailable, "authentication_unavailable", "Authentication is temporarily unavailable."
		w.Header().Set("Retry-After", "5")
	} else {
		w.Header().Set("WWW-Authenticate", `Bearer realm="gittok"`)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message, "code": code})
}

// Require preserves the existing string error field and adds a stable code.
// Guest read routes deliberately do not use this middleware.
func (v *Verifier) Require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, _, ok := extractBearer(r)
		var p Principal
		err := ErrInvalid
		if ok {
			p, err = v.Verify(r.Context(), token)
		}
		if err != nil {
			writeAuthError(w, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
	})
}

// Optional allows unauthenticated Guest requests to proceed without a Principal,
// while strictly rejecting malformed, expired, or invalid Bearer credentials
// with 401/503 when authentication is enabled on the server.
func (v *Verifier) Optional(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v == nil || !v.cfg.Enabled() {
			next.ServeHTTP(w, r)
			return
		}
		token, present, ok := extractBearer(r)
		if !present {
			next.ServeHTTP(w, r)
			return
		}
		var p Principal
		err := ErrInvalid
		if ok {
			p, err = v.Verify(r.Context(), token)
		}
		if err != nil {
			writeAuthError(w, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
	})
}
