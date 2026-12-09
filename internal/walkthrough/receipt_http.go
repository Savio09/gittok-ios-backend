package walkthrough

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
	"github.com/Savio09/gittok-ios-backend/internal/telemetry"
)

const durableRequestTimeout = 15 * time.Second

type durableRequestInput struct {
	method, key, owner, name, id string
	requestID                    string
	advice                       bool
	expectedGitHubID             int64
	request                      intentRequest
}
type durableRequestResult struct {
	receipt durableReceiptResponse
	err     error
}

func (s *DurableService) serveHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	principal, ok := auth.FromContext(r.Context())
	if !ok {
		failDurableHTTP(w, http.StatusUnauthorized, "Authentication required.")
		return
	}
	// The absolute consumer deadline includes body parsing and response writing.
	// Authentication/header parsing belongs to the enclosing server boundary.
	deadline := time.Now().Add(durableRequestTimeout)
	if earlier, ok := r.Context().Deadline(); ok && earlier.Before(deadline) {
		deadline = earlier
	}
	controller := http.NewResponseController(w)
	if controller.SetReadDeadline(deadline) != nil || controller.SetWriteDeadline(deadline) != nil {
		failDurableHTTP(w, 503, "Walkthrough transport is temporarily unavailable.")
		return
	}
	if s == nil || !s.owner.registeredLifecycle() {
		failDurableHTTP(w, 503, "Walkthrough generation is not configured.")
		return
	}
	input := durableRequestInput{method: r.Method, requestID: telemetry.RequestID(r.Context())}
	switch r.Method {
	case http.MethodPost:
		if input.id = r.PathValue("id"); input.id != "" {
			if !validArtifactID(input.id) {
				failDurableHTTP(w, 404, "Walkthrough unavailable.")
				return
			}
			input.advice = true
			break
		}
		input.owner, input.name = r.PathValue("owner"), r.PathValue("name")
		if len(input.owner) > 39 || len(input.name) > 100 || !preview.ValidIdentity(input.owner, input.name) {
			failDurableHTTP(w, 400, "Invalid repository identity.")
			return
		}
		keys := r.Header.Values("Idempotency-Key")
		if len(keys) != 1 {
			failDurableHTTP(w, 400, "A single valid Idempotency-Key is required.")
			return
		}
		if _, err := intentKeyDigest(keys[0]); err != nil {
			failDurableHTTP(w, 400, "A single valid Idempotency-Key is required.")
			return
		}
		input.key = keys[0]
	case http.MethodGet:
		input.id = r.PathValue("id")
		if !validArtifactID(input.id) {
			failDurableHTTP(w, 404, "Walkthrough unavailable.")
			return
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		failDurableHTTP(w, 405, "Method not allowed.")
		return
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	task, retry, err := s.owner.runtime.admitRequest(ctx, principal.ID)
	if err != nil {
		if errors.Is(err, errRequestPaced) {
			setDurableRetry(w, retry)
			failDurableHTTP(w, 429, "Walkthrough requests are temporarily limited.")
		} else {
			failDurableHTTP(w, 503, "Walkthrough capacity is busy.")
		}
		return
	}
	// Only this handler touches the request/body/writer. Ownership transfers to
	// the task only after validated input has been copied and the body is closed.
	var bodyErr error
	if input.advice {
		input.expectedGitHubID, bodyErr = readSuccessorAdviceBody(r.Body)
	} else if input.method == http.MethodPost {
		input.request, bodyErr = readDurableIntentBody(r.Body)
	} else {
		bodyErr = readDurableEmptyBody(r.Body)
	}
	if err := bodyErr; err != nil {
		task.returned()
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			failDurableHTTP(w, 408, "Request body timed out.")
		} else {
			message := "Expected one empty JSON object."
			if input.advice {
				message = "Expected one positive numeric repository identity."
			}
			failDurableHTTP(w, 400, message)
		}
		return
	}
	results := make(chan durableRequestResult, 1)
	go s.observeRequest(task, input, results)
	select {
	case result := <-results:
		if ctx.Err() != nil {
			return
		}
		if result.err != nil {
			writeDurableError(w, result.err)
			return
		}
		raw := result.receipt.body
		digest := sha256.Sum256(raw)
		header := receiptPayloadDigestHeader
		if input.advice {
			header = successorAdviceDigestHeader
		}
		w.Header().Set(header, hex.EncodeToString(digest[:]))
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		status := http.StatusOK
		if input.method == http.MethodPost && activeState(result.receipt.state) {
			status = http.StatusAccepted
		}
		w.WriteHeader(status)
		_, _ = w.Write(raw)
	case <-ctx.Done():
		if r.Context().Err() == nil {
			failDurableHTTP(w, 504, "Walkthrough request timed out.")
		}
	}
}

func (s *DurableService) observeRequest(task *runtimeRequest, input durableRequestInput, results chan<- durableRequestResult) {
	defer task.returned()
	if input.advice {
		advice, err := s.owner.readSuccessorAdvice(task.ctx, input.id, input.expectedGitHubID)
		var raw []byte
		if err == nil {
			raw, err = encodeSuccessorAdvice(advice)
		}
		results <- durableRequestResult{receipt: durableReceiptResponse{body: raw}, err: err}
		return
	}
	id := input.id
	if input.method == http.MethodPost {
		var begun beginIntentResult
		var err error
		if input.request.Version == 2 {
			begun, err = s.owner.beginSuccessor(task.ctx, input.key, input.owner, input.name, input.request)
		} else {
			begun, err = s.owner.runtime.BeginIntent(task.ctx, input.key, input.owner, input.name)
		}
		if err != nil {
			results <- durableRequestResult{err: err}
			return
		}
		id = begun.observation.intent.ID
		if begun.probe != nil {
			_, err = s.owner.adapter.acquireAndAdmit(*begun.probe)
			if err != nil {
				// A source/probe failure may already have a durable terminal receipt.
				// Read that receipt using its original identity, never create another key.
				if task.ctx.Err() != nil {
					results <- durableRequestResult{err: task.ctx.Err()}
					return
				}
				result, readErr := s.owner.readReceipt(task.ctx, id)
				if readErr == nil {
					results <- s.receiptResult(task, input, result, nil)
					return
				}
				results <- durableRequestResult{err: readErr}
				return
			}
		}
	}
	receipt, err := s.owner.readReceipt(task.ctx, id)
	results <- s.receiptResult(task, input, receipt, err)
}

func readDurableEmptyBody(body io.ReadCloser) error {
	if body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(body, 1025))
	closeErr := body.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if len(raw) > 1024 {
		return errIntentRequest
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil || len(object) != 0 {
		return errIntentRequest
	}
	return nil
}
func failDurableHTTP(w http.ResponseWriter, status int, message string) {
	// Refusals can precede body reading. Do not let net/http drain an untrusted
	// slow HTTP/1 body before it sends the bounded refusal.
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
func setDurableRetry(w http.ResponseWriter, retry time.Duration) {
	if retry > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(int64((retry+time.Second-1)/time.Second), 10))
	}
}
func writeDurableError(w http.ResponseWriter, err error) {
	var admission *AdmissionError
	if errors.As(err, &admission) {
		if admission.Capacity || (admission.Code != "admission_rate_limited" && admission.Code != "target_cooldown") {
			// Legacy admission carries a synthetic two-second delay for caller
			// occupancy. Only actual rate/cooldown windows have a retry horizon.
			failDurableHTTP(w, 503, "Walkthrough capacity is busy.")
		} else {
			setDurableRetry(w, admission.RetryAfter)
			failDurableHTTP(w, 429, "Walkthrough admission is temporarily limited.")
		}
		return
	}
	switch {
	case errors.Is(err, errSuccessorExists):
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}{"This action already has a successor.", "successor_exists"})
	case errors.Is(err, errIntentConflict):
		failDurableHTTP(w, 409, "This action belongs to a different repository request.")
	case errors.Is(err, ErrJobUnavailable):
		failDurableHTTP(w, 404, "Walkthrough unavailable.")
	case errors.Is(err, context.DeadlineExceeded):
		failDurableHTTP(w, 504, "Walkthrough request timed out.")
	default:
		failDurableHTTP(w, 503, "Walkthrough generation is temporarily unavailable.")
	}
}
