package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
)

type transport func(*http.Request) (*http.Response, error)

func (fn transport) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestProbeQualification(t *testing.T) {
	for _, tc := range []struct {
		name             string
		pass             bool
		creates, deletes int
	}{
		{"timely expiry", true, 1, 0},
		{"transient read", true, 1, 0},
		{"inventory forbidden", false, 0, 0},
		{"incomplete inventory", false, 0, 0},
		{"another owner", false, 1, 0},
		{"different policy", false, 1, 1},
		{"early disappearance", false, 1, 0},
		{"late disappearance", false, 1, 1},
		{"running at the deadline", false, 1, 1},
		{"stopped early", false, 1, 1},
		{"unobservable deadline", false, 1, 1},
		{"residual snapshot", false, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger, err := sandbox.InitExperiment(filepath.Join(t.TempDir(), "ledger"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ledger.Close() })
			start := time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC)
			now := start
			clock := probeClock{now: func() time.Time { return now }, wait: func(context.Context) error { now = now.Add(sampleInterval); return nil }}
			expiresAt := lease
			switch tc.name {
			case "early disappearance":
				expiresAt = time.Minute
			case "running at the deadline":
				expiresAt = lease + sampleInterval
			case "late disappearance":
				expiresAt = lease + time.Minute
			}

			var created, deleted int
			var body map[string]any
			mock := transport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Query().Get("api-version") != apiVersion {
					t.Fatal("unexpected API version")
				}
				status, data := 200, `{"value":[]}`
				switch req.Method {
				case "POST":
					if req.URL.Path != "/sandboxes" {
						t.Fatal(req.URL.Path)
					}
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
						t.Fatal(err)
					}
					created++
					data = `{"id":"sandbox-abc"}`
				case "DELETE":
					if req.URL.Path != "/sandboxes/sandbox-abc" {
						t.Fatal(req.URL.Path)
					}
					deleted++
				case "GET":
					switch req.URL.Path {
					case "/sandboxes", "/volumes", "/snapshots":
						if tc.name == "inventory forbidden" {
							status = 403
						}
						if tc.name == "incomplete inventory" {
							data = `{"value":[],"nextLink":"more"}`
						}
						if tc.name == "residual snapshot" && created > 0 && req.URL.Path == "/snapshots" {
							data = `{"value":[{"id":"leftover"}]}`
						}
					case "/sandboxes/sandbox-abc":
						age := now.Sub(start)
						switch {
						case tc.name == "transient read" && age == time.Minute, tc.name == "unobservable deadline" && age >= time.Minute:
							status = 503
						case age >= expiresAt:
							status = 404
						default:
							body["id"] = "sandbox-abc"
							body["createdAt"] = start.Format(time.RFC3339)
							body["state"] = "Running"
							switch tc.name {
							case "another owner":
								body["labels"] = map[string]string{"attempt": "other"}
							case "different policy":
								body["lifecycle"] = map[string]any{}
							case "stopped early":
								if age >= time.Minute {
									body["state"] = "Stopped"
								}
							}
							b, err := json.Marshal(body)
							if err != nil {
								t.Fatal(err)
							}
							data = string(b)
						}
					default:
						t.Fatal(req.URL.Path)
					}
				default:
					t.Fatal(req.Method)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data)), Header: make(http.Header)}, nil
			})
			a := api{client: &http.Client{Transport: mock}, group: "https://example.invalid", token: "fixture"}
			run := func() error {
				return runProbe(context.Background(), a, ledger, clock, func(f string, v ...any) { t.Log(fmt.Sprintf(f, v...)) })
			}
			err = run()
			if (err == nil) != tc.pass {
				t.Fatalf("pass=%v, error=%v", tc.pass, err)
			}
			if tc.pass && run() == nil {
				t.Fatal("replayed probe passed")
			}
			if created != tc.creates || deleted != tc.deletes {
				t.Fatalf("got %d creates and %d emergency deletes", created, deleted)
			}
		})
	}
}
