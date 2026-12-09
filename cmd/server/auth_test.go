package main

import (
	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProtectedRoutesRequireIdentityBeforeDisabledService(t *testing.T) {
	h := newRouter(nil, nil)
	for _, route := range []struct{ method, path string }{{"POST", "/v1/repos/a/b/walkthrough"}, {"GET", "/v1/walkthroughs/guess"}} {
		r := httptest.NewRequest(route.method, route.path, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 || !strings.Contains(w.Body.String(), `"error"`) || !strings.Contains(w.Body.String(), `"code":"authentication_required"`) {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
	if w.Code != 200 {
		t.Fatal("guest health denied")
	}
}
func TestOperatorPassesProtectedRouteMiddleware(t *testing.T) {
	secret := strings.Repeat("x", 40)
	v, err := auth.New(auth.Config{OperatorToken: secret}, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newAuthenticatedRouter(nil, nil, v)
	r := httptest.NewRequest(http.MethodPost, "/v1/repos/a/b/walkthrough", nil)
	r.Header.Set("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 503 || !strings.Contains(w.Body.String(), "generation is not configured") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}
