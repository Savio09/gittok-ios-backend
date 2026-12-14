package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	josejwt "github.com/go-jose/go-jose/v4/jwt"
)

type fixture struct {
	t      *testing.T
	key    *rsa.PrivateKey
	server *httptest.Server
	calls  atomic.Int32
	mu     sync.Mutex
	kid    string
	fail   bool
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, key: key, kid: "first"}
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path != "/.well-known/jwks.json" {
			t.Error("unexpected key path")
		}
		if f.fail {
			w.WriteHeader(503)
			return
		}
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &f.key.PublicKey, KeyID: f.kid, Algorithm: "RS256", Use: "sig"}}})
	}))
	t.Cleanup(f.server.Close)
	return f
}
func (f *fixture) token(kid string, change func(map[string]any)) string {
	c := map[string]any{"iss": f.server.URL, "sub": "user_test", "sid": "sess_test", "exp": time.Now().Add(time.Minute).Unix(), "nbf": time.Now().Add(-time.Minute).Unix(), "iat": time.Now().Add(-time.Minute).Unix(), "v": 2}
	if change != nil {
		change(c)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: f.key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", kid))
	if err != nil {
		f.t.Fatal(err)
	}
	token, err := josejwt.Signed(signer).Claims(c).Serialize()
	if err != nil {
		f.t.Fatal(err)
	}
	return token
}
func (f *fixture) verifier() *Verifier {
	v, err := New(Config{Issuer: f.server.URL, AllowMissingAuthorizedParty: true}, f.server.Client())
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}
func TestSessionContract(t *testing.T) {
	f := newFixture(t)
	v := f.verifier()
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
		valid  bool
	}{
		{"native missing azp", nil, true},
		{"wrong issuer", func(c map[string]any) { c["iss"] = "https://another.clerk.accounts.dev" }, false},
		{"expired", func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() }, false},
		{"future nbf", func(c map[string]any) { c["nbf"] = time.Now().Add(time.Minute).Unix() }, false},
		{"future iat", func(c map[string]any) { c["iat"] = time.Now().Add(time.Minute).Unix() }, false},
		{"missing expiry", func(c map[string]any) { delete(c, "exp") }, false},
		{"missing subject", func(c map[string]any) { delete(c, "sub") }, false},
		{"not a session", func(c map[string]any) { delete(c, "sid") }, false},
		{"pending session", func(c map[string]any) { c["sts"] = "pending" }, false},
		{"untrusted azp", func(c map[string]any) { c["azp"] = "https://evil.example" }, false},
		{"different resource audience", func(c map[string]any) { c["aud"] = "other-api" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := v.Verify(context.Background(), f.token("first", tc.change))
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v error=%v", tc.valid, err)
			}
			if tc.valid && (p.ID == "" || p.Kind != "clerk") {
				t.Fatal("missing verified principal")
			}
		})
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("key cache made %d calls", n)
	}
}
func TestAudienceAndAuthorizedParty(t *testing.T) {
	f := newFixture(t)
	v, err := New(Config{Issuer: f.server.URL, Audience: "gittok", AuthorizedParties: []string{"https://app.example"}}, f.server.Client())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		aud, azp string
		valid    bool
	}{{"gittok", "https://app.example", true}, {"other", "https://app.example", false}, {"", "https://app.example", false}, {"gittok", "", false}} {
		_, err := v.Verify(context.Background(), f.token("first", func(c map[string]any) { c["aud"] = tc.aud; c["azp"] = tc.azp }))
		if (err == nil) != tc.valid {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}
func TestRotationOutageAndUnknownKeyFloodAreBounded(t *testing.T) {
	f := newFixture(t)
	v := f.verifier()
	now := time.Now()
	v.now = func() time.Time { return now }
	if _, err := v.Verify(context.Background(), f.token("first", nil)); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.kid = "second"
	f.mu.Unlock()
	if _, err := v.Verify(context.Background(), f.token("second", nil)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cooldown: %v", err)
	}
	now = now.Add(refreshInterval)
	if _, err := v.Verify(context.Background(), f.token("second", nil)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 30 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = v.Verify(context.Background(), f.token("unknown", nil)) }()
	}
	wg.Wait()
	if f.calls.Load() != 2 {
		t.Fatalf("unknown key amplified: %d", f.calls.Load())
	}
	f.mu.Lock()
	f.fail = true
	f.mu.Unlock()
	now = now.Add(cacheTTL)
	if _, err := v.Verify(context.Background(), f.token("second", nil)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("stale cache accepted: %v", err)
	}
	if _, err := v.Verify(context.Background(), f.token("second", nil)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("outage retry: %v", err)
	}
	if f.calls.Load() != 3 {
		t.Fatal("outage amplified")
	}
}
func TestProtectedMiddleware(t *testing.T) {
	secret := strings.Repeat("a", 40)
	v, err := New(Config{OperatorToken: secret}, nil)
	if err != nil {
		t.Fatal(err)
	}
	reached := 0
	h := v.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := FromContext(r.Context())
		if !ok || p.Kind != "operator" {
			t.Error("principal missing")
		}
		reached++
		w.WriteHeader(204)
	}))
	for _, tc := range []struct {
		header string
		status int
	}{{"", 401}, {"Bearer invalid", 401}, {"Basic " + secret, 401}, {"Bearer " + secret, 204}} {
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set("Authorization", tc.header)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("status %d wanted %d", w.Code, tc.status)
		}
		if strings.Contains(w.Body.String(), secret) {
			t.Fatal("credential exposed")
		}
		if tc.status == 401 {
			var body map[string]any
			if json.Unmarshal(w.Body.Bytes(), &body) != nil || body["error"] == nil || body["code"] != "authentication_required" {
				t.Fatal("incompatible error")
			}
		}
	}
	if reached != 1 {
		t.Fatal("unauthenticated handler reached")
	}
}
func TestConfigurationFailsClosed(t *testing.T) {
	for _, cfg := range []Config{{Issuer: "http://clerk.example", AllowMissingAuthorizedParty: true}, {Issuer: "https://clerk.example/path", AllowMissingAuthorizedParty: true}, {Issuer: "https://clerk.example"}, {OperatorToken: "short"}, {Audience: "unused"}} {
		if _, err := New(cfg, nil); err == nil {
			t.Fatalf("unsafe configuration accepted: %+v", cfg)
		}
	}
}

func TestInvalidSignaturesAndHeaderAlgorithmsAreRejected(t *testing.T) {
	f := newFixture(t)
	v := f.verifier()
	valid := f.token("first", nil)
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f.key = other // server now advertises a different key from the signed token
	if _, err := v.Verify(context.Background(), valid); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad signature accepted: %v", err)
	}
	for _, token := range []string{"not-a-token", strings.Repeat("x", maxTokenBytes+1), "eyJhbGciOiJub25lIiwia2lkIjoiZmlyc3QifQ.eyJzdWIiOiJ1c2VyIn0."} { // gitleaks:allow -- deliberately unsigned rejection fixture, not a credential
		if _, err := v.Verify(context.Background(), token); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid token: %v", err)
		}
	}
}
func TestJWKSRejectsRedirectsOversizeAndMalformedResponses(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
	defer target.Close()
	for _, tc := range []struct {
		name, body string
		redirect   bool
	}{{"redirect", "", true}, {"oversize", strings.Repeat(" ", maxKeyBytes+1), false}, {"malformed", `{"keys":[null]}`, false}, {"empty", `{"keys":[]}`, false}} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.redirect {
					http.Redirect(w, r, target.URL, 302)
					return
				}
				w.Write([]byte(tc.body))
			}))
			defer server.Close()
			v, err := New(Config{Issuer: server.URL, AllowMissingAuthorizedParty: true}, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			for range 3 {
				if _, err := v.key(context.Background(), "kid"); !errors.Is(err, ErrUnavailable) {
					t.Fatalf("bad response accepted: %v", err)
				}
			}
			if calls.Load() != 1 {
				t.Fatal("failed response amplified")
			}
		})
	}
	if redirected.Load() != 0 {
		t.Fatal("JWKS redirect followed")
	}
}
func TestKeyWaiterCancellationDoesNotCancelSharedFetch(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		close(started)
		<-release
		w.Write([]byte(`{"keys":[]}`))
	}))
	defer server.Close()
	v, err := New(Config{Issuer: server.URL, AllowMissingAuthorizedParty: true}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := v.key(ctx, "a"); done <- err }()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled waiter blocked")
	}
	second := make(chan error, 1)
	go func() { _, err := v.key(context.Background(), "b"); second <- err }()
	close(release)
	if err := <-second; !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("waiter triggered separate refresh")
	}
}
func TestDuplicateAuthorizationAndInvalidPrincipalAreRejected(t *testing.T) {
	secret := strings.Repeat("x", 40)
	v, _ := New(Config{OperatorToken: secret}, nil)
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Add("Authorization", "Bearer "+secret)
	r.Header.Add("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	v.Require(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("duplicate credentials accepted") })).ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
	for _, id := range []string{"", strings.Repeat("a", 513), "a\nb"} {
		if _, ok := FromContext(WithPrincipal(context.Background(), Principal{ID: id})); ok {
			t.Fatal("invalid identity accepted")
		}
	}
}
