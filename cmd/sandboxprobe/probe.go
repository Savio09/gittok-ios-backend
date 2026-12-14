package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
)

//go:embed probe.json
var probeBody []byte

const apiVersion = "2026-09-01-preview"
const lease = 120 * time.Second
const sampleInterval = 5 * time.Second
const observationTolerance = 3 * sampleInterval

var instanceID = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$")
var uuid = regexp.MustCompile("^[a-fA-F0-9]{8}(-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12}$")

type api struct {
	client *http.Client
	group  string
	token  string
}

func (a api) call(ctx context.Context, method, path string, data []byte, result any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.group+"/"+path+"?api-version="+apiVersion, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var detail struct {
			Error struct{ Code, Message string }
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&detail)
		return resp.StatusCode, fmt.Errorf("Azure returned HTTP %d for %s %s (%q %q)", resp.StatusCode, method, path, detail.Error.Code, detail.Error.Message)
	}
	if result != nil {
		const limit = 32 << 10
		b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil {
			return resp.StatusCode, err
		}
		if len(b) > limit {
			return resp.StatusCode, errors.New("response exceeds the probe allowance")
		}
		if err := json.Unmarshal(b, result); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

func (a api) emptyInventory(ctx context.Context) error {
	for _, name := range []string{"sandboxes", "snapshots", "volumes"} {
		var page struct {
			Value    *[]json.RawMessage
			NextLink string
		}
		if _, err := a.call(ctx, http.MethodGet, name, nil, &page); err != nil {
			return err
		}
		if page.Value == nil || len(*page.Value) != 0 || page.NextLink != "" {
			return fmt.Errorf("%s inventory is nonempty or incomplete", name)
		}
	}
	return nil
}

type instance struct {
	ID        string
	State     string
	CreatedAt time.Time
	Labels    map[string]string
	Lifecycle struct {
		Delete struct {
			Enabled bool
			Trigger string
			Seconds int `json:"deleteIntervalInSeconds"`
		} `json:"autoDeletePolicy"`
		Suspend struct {
			Enabled  bool
			Interval int
			Mode     string
		} `json:"autoSuspendPolicy"`
	}
}

func (v instance) expected(attempt string) bool {
	return v.Labels["attempt"] == attempt && v.Labels["purpose"] == "expiry-qualification" &&
		v.Lifecycle.Delete.Enabled && v.Lifecycle.Delete.Trigger == "AfterCreation" && v.Lifecycle.Delete.Seconds == int(lease.Seconds()) &&
		v.Lifecycle.Suspend.Enabled && v.Lifecycle.Suspend.Interval == 300 && v.Lifecycle.Suspend.Mode == "None"
}

type probeClock struct {
	now  func() time.Time
	wait func(context.Context) error
}

func runProbe(ctx context.Context, a api, ledger *sandbox.Experiment, clock probeClock, report func(string, ...any)) error {
	if err := a.emptyInventory(ctx); err != nil {
		return err
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(probeBody, &body); err != nil {
		return err
	}
	var labels map[string]string
	if err := json.Unmarshal(body["labels"], &labels); err != nil {
		return err
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(append([]byte(a.group+"\n"), probeBody...)))
	// XS retail compute is $0.0009 for 120 seconds. Keep a conservative
	// 25-cent reservation for this probe even after confirmed teardown.
	attempt, fresh, err := ledger.Reserve("sav53-operator", "azure-expiry-v1", fingerprint, sandbox.Exposure{MaxMicros: 250000, TransferBytes: 8 << 20})
	if err != nil {
		return err
	}
	if !fresh {
		return fmt.Errorf("attempt %s already reserved; reconcile its receipt before further work", attempt)
	}
	labels["attempt"] = attempt
	body["labels"], err = json.Marshal(labels)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	report("reserved attempt=%s maximum_usd=0.25", attempt)
	posted := clock.now()
	var created instance
	if _, err = a.call(ctx, http.MethodPost, "sandboxes", payload, &created); err != nil {
		return fmt.Errorf("create outcome needs reconciliation: %w", err)
	}
	if !instanceID.MatchString(created.ID) {
		return errors.New("create returned an unrecognized instance ID; reservation retained")
	}
	path := "sandboxes/" + created.ID
	report("created id=%s", created.ID)
	var nearExpiry bool
	var previousState string
	var failure error
	var createdAt time.Time
	owned := false
	deadline := posted.Add(lease + observationTolerance + sampleInterval)
	for !clock.now().After(deadline) {
		var live instance
		readStarted := clock.now()
		status, getErr := a.call(ctx, http.MethodGet, path, nil, &live)
		if status == http.StatusNotFound || status == http.StatusGone {
			age := clock.now().Sub(createdAt)
			if nearExpiry && age >= lease && age <= lease+observationTolerance {
				if err := a.emptyInventory(ctx); err != nil {
					return err
				}
				if err := ledger.ConfirmTeardown(attempt); err != nil {
					return err
				}
				report("passed id=%s observed expiry after %s; sandbox, snapshot and volume inventories empty", created.ID, clock.now().Sub(createdAt).Round(time.Second))
				return nil
			}
			if owned {
				return errors.New("instance disappeared outside the verified expiry window; reservation retained")
			}
		} else if getErr != nil {
			failure = fmt.Errorf("observation interrupted: %w", getErr)
			if status != 0 && status != http.StatusTooManyRequests && status < 500 {
				break
			}
		} else {
			if live.ID != created.ID || live.Labels["attempt"] != attempt {
				return errors.New("instance ownership mismatch; reservation retained")
			}
			owned = true
			failure = nil
			if !live.expected(attempt) {
				failure = errors.New("the service did not return the requested creation and idle policies")
				break
			}
			if live.CreatedAt.IsZero() || live.CreatedAt.Before(posted.Add(-5*time.Second)) || live.CreatedAt.After(clock.now().Add(5*time.Second)) {
				break
			}
			if !createdAt.IsZero() && !createdAt.Equal(live.CreatedAt) {
				break
			}
			createdAt = live.CreatedAt
			deadline = createdAt.Add(lease + observationTolerance)
			elapsed := clock.now().Sub(createdAt)
			if previousState != live.State {
				report("state=%s age=%s", live.State, elapsed.Round(time.Second))
				previousState = live.State
			}
			switch live.State {
			case "Running":
				// Allow a later 404 to account for time between samples. A positive
				// read started after the deadline is direct evidence of an overrun.
				if !readStarted.Before(createdAt.Add(lease)) {
					failure = fmt.Errorf("Azure still reported Running at age %s", elapsed.Round(time.Second))
				} else if !nearExpiry && elapsed >= lease-2*sampleInterval && elapsed < lease {
					nearExpiry = true
					report("running near deadline age=%s", elapsed.Round(time.Second))
				}
			case "Creating":
				if nearExpiry {
					failure = errors.New("instance returned to Creating before deletion")
				}
			default:
				failure = fmt.Errorf("unexpected sandbox state %q", live.State)
			}
			if failure != nil {
				break
			}
		}
		if err := clock.wait(ctx); err != nil {
			failure = err
			break
		}
	}
	// Only the exact instance whose attempt label was read back is eligible
	// for emergency cleanup. An explicit deletion can never pass the test.
	if owned {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		status, err := a.call(cleanup, http.MethodDelete, path, nil, nil)
		report("emergency delete id=%s http=%d", created.ID, status)
		if err != nil {
			return errors.Join(failure, fmt.Errorf("automatic expiry unverified, emergency cleanup: %w", err))
		}
	}
	return errors.Join(errors.New("automatic expiry unverified; reservation retained, check the exact instance and inventory"), failure)
}
