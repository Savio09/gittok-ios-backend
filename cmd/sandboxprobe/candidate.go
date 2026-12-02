package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
)

const firstCommit = "478b6ec346e3787f589e4af751378d06ded4cbbc"

type clipObservation struct {
	Attempt, Commit                 string
	Key                             sandbox.Direction
	Control, Before, After, Settled sandbox.Board
	Millis                          [5]int
	MediaBytes                      int    `json:"media_bytes"`
	Digest                          string `json:"media_sha256"`
}

func (o clipObservation) verify(attempt string, media []byte) bool {
	sum := sha256.Sum256(media)
	if o.Attempt != attempt || o.Commit != firstCommit || len(media) == 0 || len(media) > 5<<20 || o.MediaBytes != len(media) || o.Digest != hex.EncodeToString(sum[:]) {
		return false
	}
	for i, v := range o.Millis {
		if v < 0 || v > 60000 || (i > 0 && v <= o.Millis[i-1]) {
			return false
		}
	}
	return o.Millis[1]-o.Millis[0] >= 250 && o.Millis[4]-o.Millis[3] >= 250 && sandbox.ObservedMove(o.Control, o.Before, o.Key, o.After, o.Settled)
}

func readPrivateJSON(dir, name string, v any) error {
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 16385))
	if err != nil {
		return err
	}
	if len(data) > 16384 {
		return errors.New("private receipt too large")
	}
	return json.Unmarshal(data, v)
}

// Record this experiment's teardown after verifying the collected bytes and
// the board rules. Production publication separately requires observer signing.
func reconcileCandidate(ctx context.Context, a api, ledger *sandbox.Experiment, dir string) error {
	var booking struct {
		Attempt string
		Digest  string `json:"policy_digest"`
	}
	var instance, cleanup struct {
		Attempt, ID string
		Age         float64 `json:"age_absent_seconds"`
	}
	var obs clipObservation
	for _, r := range []struct {
		name string
		v    any
	}{{"reservation.json", &booking}, {"instance.json", &instance}, {"cleanup.json", &cleanup}, {"observation.json", &obs}} {
		if err := readPrivateJSON(dir, r.name, r.v); err != nil {
			return err
		}
	}
	if !uuid.MatchString(instance.ID) || instance.ID != cleanup.ID || instance.Attempt != booking.Attempt || cleanup.Attempt != booking.Attempt || cleanup.Age <= 0 || cleanup.Age > 600 {
		return errors.New("candidate teardown does not match the reservation")
	}
	key := "2048-runtime-" + booking.Digest
	content, err := cleanupFingerprint(a.group, key, booking.Digest)
	if err != nil {
		return err
	}
	id, err := ledger.ReservationID("sav53-operator", key, content)
	if err != nil || id != booking.Attempt {
		return errors.New("no matching reserved candidate")
	}
	f, err := os.Open(filepath.Join(dir, "2048.mp4"))
	if err != nil {
		return err
	}
	defer f.Close()
	media, err := io.ReadAll(io.LimitReader(f, (5<<20)+1))
	if err != nil {
		return err
	}
	if !obs.verify(id, media) {
		return errors.New("candidate media, timing or board rule mismatch")
	}
	status, _ := a.call(ctx, http.MethodGet, "sandboxes/"+cleanup.ID, nil, nil)
	if status != 404 && status != 410 {
		return fmt.Errorf("candidate absence not confirmed (HTTP %d)", status)
	}
	if err := a.emptyInventory(ctx); err != nil {
		return err
	}
	if err := ledger.ConfirmTeardown(id); err != nil {
		return err
	}
	fmt.Println("Verified 2048 arrow, legal slide, spawn, settled board, media digest and Azure teardown.")
	return nil
}
