package walkthrough

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

var (
	ErrJobsBusy       = errors.New("walkthrough capacity unavailable")
	ErrJobUnavailable = errors.New("walkthrough job unavailable")
)

const storyPolicy = "source-story-v1"

type Runner interface {
	Run(context.Context, string, *Investigation, func(string)) (Accepted, error)
}
type ServiceConfig struct {
	// RequireIdentity is enabled by the production HTTP composition. Internal offline
	// analysis fixtures may omit it; anonymous receipts can never enter a protected service.
	RequireIdentity  bool
	AdmissionLimits  AdmissionLimits
	VisibilityLimits githubclient.VisibilityLimits
	Limits           analysis.Limits
	JournalPath      string
	MaxJobs          int
	TTL              time.Duration
}
type Job struct {
	ReasonCode         string                `json:"reason_code,omitempty"`
	RetryUntil         string                `json:"retry_until,omitempty"`
	GitHubID           int64                 `json:"github_id,omitempty"`
	UnavailabilityKind string                `json:"unavailability_kind,omitempty"`
	ID                 string                `json:"id"`
	State              string                `json:"state"`
	Stage              string                `json:"stage,omitempty"`
	PollAfterMS        int                   `json:"poll_after_ms"`
	Preview            *apimodel.RepoPreview `json:"preview,omitempty"`
	Message            string                `json:"message,omitempty"`
}
type jobRecord struct {
	Job
	Identity         Identity  `json:"identity"`
	OwnerID          string    `json:"owner_id,omitempty"`
	Created          time.Time `json:"created"`
	Completed        time.Time `json:"completed,omitempty"`
	key              string
	session          *Investigation
	reusable         bool
	visibilityEpoch  uint64
	admissionTarget  string
	executionPending bool
	executionRunning bool
}
type visibilityChecker interface {
	Acquire(context.Context, githubclient.VisibilityIdentity) (*githubclient.VisibilityPermit, error)
	Close()
}
type Service struct {
	mu         sync.Mutex
	github     PublicGitHub
	runner     Runner
	cfg        ServiceConfig
	journal    *jobJournal
	records    map[string]*jobRecord
	keys       map[string]string
	queue      chan string
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	pending    int
	admission  *admissionPolicy
	visibility visibilityChecker
	closed     bool
	broken     bool
}

func NewService(g PublicGitHub, runner Runner, cfg ServiceConfig) (*Service, error) {
	if g == nil || runner == nil || (g.Mode() != "anonymous" && g.Mode() != "public-token") {
		return nil, ErrJobUnavailable
	}
	if err := cfg.Limits.Validate(); err != nil {
		return nil, err
	}
	if cfg.MaxJobs < 1 || cfg.MaxJobs > 128 || cfg.TTL <= 0 || cfg.TTL > 24*time.Hour {
		return nil, ErrJobUnavailable
	}
	var policy *admissionPolicy
	if cfg.RequireIdentity || cfg.AdmissionLimits != (AdmissionLimits{}) {
		if cfg.AdmissionLimits == (AdmissionLimits{}) {
			cfg.AdmissionLimits = DefaultAdmissionLimits()
		}
		var err error
		policy, err = newAdmissionPolicy(cfg.AdmissionLimits)
		if err != nil {
			return nil, err
		}
	}
	if cfg.VisibilityLimits == (githubclient.VisibilityLimits{}) {
		cfg.VisibilityLimits = githubclient.DefaultVisibilityLimits()
	}
	if err := cfg.VisibilityLimits.Validate(); err != nil {
		return nil, err
	}
	journal, records, err := openJobJournal(cfg.JournalPath, cfg.MaxJobs)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{admission: policy, github: g, runner: runner, cfg: cfg, journal: journal, records: records, keys: map[string]string{}, queue: make(chan string, cfg.MaxJobs), ctx: ctx, cancel: cancel, done: make(chan struct{})}
	visibility, err := githubclient.NewVisibilityGate(ctx, g, cfg.VisibilityLimits, s.invalidateRepository)
	if err != nil {
		cancel()
		journal.close()
		return nil, err
	}
	s.visibility = visibility
	// Bodies and target sessions are intentionally ephemeral. Restart never
	// replays work that may have charged the provider.
	for _, r := range records {
		if policy != nil && r.State == "failed" {
			if err := policy.restoreFailure(canonicalAdmissionTarget(r.Identity.RepoID), r.Completed); err != nil {
				cancel()
				journal.close()
				return nil, err
			}
		}
		r.Preview = nil
		r.Stage = ""
		r.PollAfterMS = 0
		if activeState(r.State) {
			r.State = "interrupted"
			r.Completed = time.Now().UTC()
			r.Message = "Generation was interrupted. Start a new walkthrough to try again."
		} else if r.State == "ready" {
			r.State = "unavailable"
			r.Message = "This walkthrough is no longer available. Start it again."
		}
	}
	if err := s.persistLocked(); err != nil {
		cancel()
		journal.close()
		return nil, err
	}
	go s.work()
	return s, nil
}
func activeState(state string) bool {
	return state == "queued" || state == "reading" || state == "writing" || state == "reviewing"
}
func jobKey(i Identity) string {
	return fmt.Sprintf("%s:%d:%s/%s@%s", storyPolicy, i.RepoID, i.Owner, i.Name, i.Commit)
}
func (s *Service) persistLocked() error {
	if err := s.journal.save(s.records); err != nil {
		s.broken = true
		s.cancel()
		return ErrJobUnavailable
	}
	return nil
}

// Failed receipts are durable cooldown tombstones until their original failure
// window ends, even if ordinary receipt TTL or cache pressure would evict them.
func (s *Service) retainsFailure(r *jobRecord) bool {
	return s.admission != nil && r.State == "failed" && s.admission.now().Before(r.Completed.Add(s.admission.limits.FailureCooldown))
}
func holdsExecution(r *jobRecord) bool { return r.executionPending || r.executionRunning }

// invalidateRepository runs under the visibility gate, then the service lock.
// Only control state is persisted here; ledger outcomes remain worker-owned.
func (s *Service) invalidateRepository(repoID int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.broken {
		return ErrJobUnavailable
	}
	changed := false
	for _, r := range s.records {
		if r.Identity.RepoID != repoID {
			continue
		}
		changed = true
		r.visibilityEpoch++
		r.Preview = nil
		r.reusable = false
		if s.keys[r.key] == r.ID {
			delete(s.keys, r.key)
		}
		if r.State == "ready" || activeState(r.State) {
			if activeState(r.State) {
				r.Completed = time.Now().UTC()
			}
			r.State = "unavailable"
			r.Stage = ""
			r.PollAfterMS = 0
			r.Message = visibilityMessage
		}
		if r.session != nil {
			r.session.Close()
		}
		// Pending/running reservations stay held until the worker skips or exits.
	}
	if changed {
		return s.persistLocked()
	}
	return nil
}
func (s *Service) releaseTargetLocked(r *jobRecord, failed bool) {
	if r.admissionTarget == "" {
		return
	}
	if s.admission != nil {
		s.admission.finishAt(r.admissionTarget, failed, r.Completed)
	}
	r.admissionTarget = ""
}
func (s *Service) expireLocked() error {
	changed := false
	for id, r := range s.records {
		completed := r.Completed
		if completed.IsZero() {
			completed = r.Created
		}
		if !activeState(r.State) && !holdsExecution(r) && !s.retainsFailure(r) && time.Since(completed) > s.cfg.TTL {
			delete(s.records, id)
			changed = true
			if s.keys[r.key] == id {
				delete(s.keys, r.key)
			}
		}
	}
	if changed {
		return s.persistLocked()
	}
	return nil
}
func (s *Service) Start(caller context.Context, owner, name string) (Job, error) {
	if err := caller.Err(); err != nil {
		return Job{}, err
	}
	principal, authenticated := auth.FromContext(caller)
	if s.cfg.RequireIdentity && !authenticated {
		return Job{}, ErrJobUnavailable
	}
	if !preview.ValidIdentity(owner, name) {
		return Job{}, ErrSourceUnavailable
	}
	s.mu.Lock()
	if s.closed || s.broken {
		s.mu.Unlock()
		return Job{}, ErrJobUnavailable
	}
	if err := s.expireLocked(); err != nil {
		s.mu.Unlock()
		return Job{}, err
	}
	// Canonical probes are separately bounded even when all job slots are in
	// use. A duplicate can still find its active receipt without a new worker.
	if s.pending >= s.cfg.MaxJobs {
		s.mu.Unlock()
		return Job{}, ErrJobsBusy
	}
	target := admissionTarget(owner, name)
	if s.admission != nil {
		active, globalActive := 0, 0
		for _, record := range s.records {
			retainedFailure := s.retainsFailure(record)
			if retainedFailure {
				// Known canonical slugs can be rejected before another probe. Unknown
				// aliases remain rate-bounded and are checked after identity resolution.
				if admissionTarget(record.Identity.Owner, record.Identity.Name) == target {
					err := rejectAdmission("target_cooldown", record.Completed.Add(s.admission.limits.FailureCooldown).Sub(s.admission.now()), false)
					s.mu.Unlock()
					return Job{}, err
				}
				globalActive++
			}
			if activeState(record.State) || holdsExecution(record) {
				if !retainedFailure {
					globalActive++
				}
				if record.OwnerID == principal.ID {
					active++
				}
			}
		}
		if err := s.admission.acquire(principal.ID, target, active, globalActive, s.cfg.MaxJobs); err != nil {
			s.mu.Unlock()
			return Job{}, err
		}
	}
	s.pending++
	s.mu.Unlock()
	failedProbe, keepTarget := false, false
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.pending--
		if s.admission != nil {
			s.admission.release(principal.ID, target, failedProbe, keepTarget)
		}
	}()
	// Until admission, a disconnected caller owns no background job. The
	// probe must stop for either caller cancellation or service shutdown.
	probeCtx, cancelProbe := context.WithCancel(s.ctx)
	stopCaller := context.AfterFunc(caller, cancelProbe)
	defer stopCaller()
	inv, err := beginInvestigation(probeCtx, s.github, owner, name, s.cfg.Limits, false)
	if err != nil {
		failedProbe = caller.Err() == nil && s.ctx.Err() == nil
		cancelProbe()
		return Job{}, err
	}
	cancelInvestigation := inv.cancel
	inv.cancel = func() {
		cancelInvestigation()
		cancelProbe()
	}
	keep := false
	defer func() {
		if !keep {
			inv.Close()
		}
	}()
	// Detach before transferring ownership; admit rechecks the caller under
	// its lock. Cancellation after admission must not destroy accepted work.
	stopCaller()
	job, created, err := s.admit(caller, inv, &target)
	keepTarget = created
	keep = created
	if err == nil && job.State == "ready" {
		return s.Get(caller, job.ID)
	}
	return job, err
}

// admit holds the registry lock only for state changes. Cached source still
// passes Get's fresh visibility gate after this lock has been released.
func (s *Service) admit(caller context.Context, inv *Investigation, target *string) (Job, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := caller.Err(); err != nil {
		return Job{}, false, err
	}
	if s.closed || s.broken {
		return Job{}, false, ErrJobUnavailable
	}
	if err := s.expireLocked(); err != nil {
		return Job{}, false, err
	}
	principal, authenticated := auth.FromContext(caller)
	if s.cfg.RequireIdentity && !authenticated {
		return Job{}, false, ErrJobUnavailable
	}
	canonical := canonicalAdmissionTarget(inv.Snapshot().Identity.RepoID)
	if s.admission != nil {
		if err := s.admission.checkCooldown(canonical); err != nil {
			return Job{}, false, err
		}
	}
	// Receipts are caller-owned. A future artifact store may share public content,
	// but must not share another caller's receipt or admission allowance.
	key := principal.ID + "\x00" + jobKey(inv.Snapshot().Identity)
	if id := s.keys[key]; id != "" {
		if r := s.records[id]; r != nil && (activeState(r.State) || (r.State == "ready" && r.reusable && time.Since(r.Completed) < s.cfg.TTL)) {
			if r.State == "ready" {
				return Job{ID: id, State: "ready"}, false, nil
			}
			return cloneJob(r.Job), false, nil
		}
	}
	// Only terminal records outside a live failure cooldown may be removed.
	// Spending reservations remain independent of this receipt capacity.
	var evict *jobRecord
	if len(s.records) >= s.cfg.MaxJobs {
		var oldest *jobRecord
		for _, r := range s.records {
			if !activeState(r.State) && !holdsExecution(r) && !s.retainsFailure(r) && (oldest == nil || r.Created.Before(oldest.Created)) {
				oldest = r
			}
		}
		if oldest == nil {
			return Job{}, false, ErrJobsBusy
		}
		evict = oldest
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Job{}, false, ErrJobUnavailable
	}
	if s.admission != nil {
		if err := s.admission.promoteTarget(*target, canonical); err != nil {
			return Job{}, false, err
		}
		*target = canonical
	}
	if evict != nil {
		delete(s.records, evict.ID)
		if s.keys[evict.key] == evict.ID {
			delete(s.keys, evict.key)
		}
	}
	id := hex.EncodeToString(raw[:])
	r := &jobRecord{Job: Job{ID: id, State: "queued", PollAfterMS: 1000}, Identity: inv.Snapshot().Identity, OwnerID: principal.ID, Created: time.Now().UTC(), key: key, session: inv}
	r.admissionTarget = *target
	r.executionPending = true
	s.records[id] = r
	s.keys[key] = id
	if err := s.persistLocked(); err != nil {
		delete(s.records, id)
		delete(s.keys, key)
		return Job{}, false, err
	}
	s.queue <- id
	return cloneJob(r.Job), true, nil
}
func (s *Service) Get(ctx context.Context, id string) (Job, error) {
	if err := ctx.Err(); err != nil {
		return Job{}, err
	}
	if len(id) != 32 {
		return Job{}, ErrJobUnavailable
	}
	if _, err := hex.DecodeString(id); err != nil {
		return Job{}, ErrJobUnavailable
	}
	s.mu.Lock()
	if s.closed || s.broken {
		s.mu.Unlock()
		return Job{}, ErrJobUnavailable
	}
	if err := s.expireLocked(); err != nil {
		s.mu.Unlock()
		return Job{}, err
	}
	r := s.records[id]
	principal, authenticated := auth.FromContext(ctx)
	if r == nil || r.OwnerID != principal.ID || (s.cfg.RequireIdentity && (!authenticated || r.OwnerID == "")) {
		s.mu.Unlock()
		return Job{}, ErrJobUnavailable
	}
	if r.State != "ready" {
		j := cloneJob(r.Job)
		s.mu.Unlock()
		return j, nil
	}
	identity, epoch := r.Identity, r.visibilityEpoch
	s.mu.Unlock()
	// All source-bearing receipt paths, including POST cache reuse, enter this
	// current-visibility gate. Only overlapping probes share service-owned work.
	permit, err := s.visibility.Acquire(ctx, githubclient.VisibilityIdentity{RepoID: identity.RepoID, Owner: identity.Owner, Name: identity.Name})
	if callerErr := ctx.Err(); callerErr != nil {
		if permit != nil {
			permit.Close()
		}
		return Job{}, callerErr
	}
	if err != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || s.broken {
			return Job{}, ErrJobUnavailable
		}
		if expireErr := s.expireLocked(); expireErr != nil {
			return Job{}, expireErr
		}
		current := s.records[id]
		if current != r {
			return Job{}, ErrJobUnavailable
		}
		// Shared identity epochs fence other receipts; this local epoch also fences
		// any older publication work on the current receipt.
		current.visibilityEpoch++

		return hiddenJob(id), nil
	}
	defer permit.Close()
	var result Job
	// Gate before service is the sole nested lock order. Publication performs
	// only bounded local validation and a clone, without journal/network I/O.
	err = permit.Publish(func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		current := s.records[id]
		if s.closed || s.broken || current != r || current.OwnerID != principal.ID {
			return ErrJobUnavailable
		}
		completed := current.Completed
		if completed.IsZero() {
			completed = current.Created
		}
		if time.Since(completed) > s.cfg.TTL {
			return ErrJobUnavailable
		}
		if current.visibilityEpoch != epoch || current.State != "ready" || current.Preview == nil {
			result = hiddenJob(id)
			return nil
		}
		result = cloneJob(current.Job)
		return nil
	})
	if errors.Is(err, githubclient.ErrVisibilitySuperseded) {
		return hiddenJob(id), nil
	}
	return result, err
}

const visibilityMessage = "The repository could not be verified as publicly available."

func hiddenJob(id string) Job { return Job{ID: id, State: "unavailable", Message: visibilityMessage} }
func cloneJob(j Job) Job {
	if j.Preview != nil {
		data, _ := json.Marshal(j.Preview)
		var p apimodel.RepoPreview
		_ = json.Unmarshal(data, &p)
		j.Preview = &p
	}
	return j
}
func (s *Service) work() {
	defer close(s.done)
	for {
		select {
		case <-s.ctx.Done():
			return
		case id := <-s.queue:
			s.execute(id)
		}
	}
}
func (s *Service) execute(id string) {
	s.mu.Lock()
	r := s.records[id]
	if r == nil {
		s.mu.Unlock()
		return
	}
	if s.closed || s.broken || r.State != "queued" {
		if r.executionPending && !r.executionRunning {
			r.executionPending = false
			if r.session != nil {
				r.session.Close()
				r.session = nil
			}
			s.releaseTargetLocked(r, false)
		}
		s.mu.Unlock()
		return
	}
	inv := r.session
	if s.admission != nil && s.admission.coolingDown(r.admissionTarget) {
		// Another admitted caller's execution failed while this receipt was
		// queued. Do not dispatch the same target or extend the original cooldown.
		r.State = "cancelled"
		r.Stage = ""
		r.PollAfterMS = 0
		r.Completed = time.Now().UTC()
		r.Message = "A recent walkthrough for this repository failed. Try again after the cooldown."
		r.session = nil
		r.executionPending = false
		s.releaseTargetLocked(r, false)
		_ = s.persistLocked()
		s.mu.Unlock()
		inv.Close()
		log.Printf("gittok: walkthrough job=%s state=cancelled code=target_cooldown", id)
		return
	}
	r.executionPending = false
	r.executionRunning = true
	r.State = "reading"
	if err := s.persistLocked(); err != nil {
		r.executionRunning = false
		s.releaseTargetLocked(r, false)
		s.mu.Unlock()
		inv.Close()
		return
	}
	s.mu.Unlock()
	defer func() {
		inv.Close()
		s.mu.Lock()
		defer s.mu.Unlock()
		r.executionRunning = false
		r.session = nil
		s.releaseTargetLocked(r, r.State == "failed")
	}()
	stage := func(state string) {
		if state != "reading" && state != "writing" && state != "reviewing" {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.records[id] != r || s.closed || s.broken || !activeState(r.State) {
			return
		}
		r.State = state
		r.Stage = state
		_ = s.persistLocked()
	}
	err := inv.Seed()
	var accepted Accepted
	if err == nil {
		accepted, err = s.runner.Run(inv.Context(), id, inv, stage)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Pointer ownership and active state fence late completion after shutdown,
	// eviction or an interrupted generation. No worker can overwrite its successor.
	if s.records[id] != r || s.closed || s.broken || !activeState(r.State) {
		return
	}
	r.session = nil
	lastStage := r.State
	r.Stage = ""
	r.PollAfterMS = 0
	r.Completed = time.Now().UTC()
	validResult := err == nil && accepted.ID() != "" && accepted.Identity() == r.Identity && inv.Outcome() != analysis.OutcomeIdentityWithheld && inv.Context().Err() == nil
	var ready Job
	if validResult {
		p := storyPreview(inv.Repo(), accepted, inv.Snapshot().CapturedAt)
		ready = r.Job
		ready.Preview, ready.State = &p, "ready"
		_, err = measureReadyJob(ready)
	}
	if !validResult || err != nil {
		r.State = "failed"
		r.Message = "A source-grounded walkthrough could not be completed. The source preview is still available."
		r.Preview = nil
		r.reusable = false
	} else {
		r.Job = ready
		r.reusable = inv.Outcome().Cacheable() && inv.Snapshot().Complete
	}

	code := "accepted"
	if r.State != "ready" {
		code = "generation_failed"
		var status *ProviderStatusError
		if errors.As(err, &status) {
			code = fmt.Sprintf("provider_http_%d", status.Status)
		} else {
			switch {
			case errors.Is(err, generation.ErrBudgetExceeded):
				code = "spending_limit"
			case errors.Is(err, context.DeadlineExceeded):
				code = "deadline"
			case errors.Is(err, context.Canceled):
				code = "cancelled"
			case errors.Is(err, ErrStoryRejected):
				code = "story_rejected"
			case errors.Is(err, ErrGenerationBudget):
				code = "generation_limit"
			case errors.Is(err, ErrIdentityWithheld):
				code = "identity_withheld"
			}
		}
	}
	log.Printf("gittok: walkthrough job=%s state=%s stage=%s code=%s duration_ms=%d", id, r.State, lastStage, code, time.Since(r.Created).Milliseconds())
	_ = s.persistLocked()
}
func storyPreview(repo githubclient.Repo, a Accepted, captured time.Time) apimodel.RepoPreview {
	return attachNarrative(legacyPreviewFrame(repo, captured), a.Sections())
}

// legacyPreviewFrame preserves the current card metadata projection without
// activating SourceContext. Investigation owns immutable repo/capture inputs;
// Verify checks current public identity without replacing those observations.
func legacyPreviewFrame(repo githubclient.Repo, captured time.Time) apimodel.RepoPreview {
	p := preview.Build(preview.Input{Repo: repo, CapturedAt: captured})
	p.Presentation, p.Description, p.Sections = "walkthrough", "", nil
	return p
}

func (s *Service) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.cancel()
	for _, r := range s.records {
		if activeState(r.State) {
			r.State = "interrupted"
			r.Stage = ""
			r.Preview = nil
			r.PollAfterMS = 0
			r.Completed = time.Now().UTC()
		}
		if r.session != nil {
			r.session.Close()
		}
		if r.executionPending && !r.executionRunning {
			r.executionPending = false
			r.session = nil
			s.releaseTargetLocked(r, false)
		}
	}
	err := s.persistLocked()
	s.mu.Unlock()
	s.visibility.Close()
	<-s.done
	closeErr := s.journal.close()
	if err != nil {
		return err
	}
	return closeErr
}

// Handler supports the POST repository route and GET job route. Nil services
// explicitly report unconfigured generation without changing source previews.
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		fail := func(status int, message string) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
		}
		if s == nil {
			fail(503, "Walkthrough generation is not configured.")
			return
		}
		if r.Method == http.MethodPost && r.PathValue("id") != "" {
			fail(503, "Successor advice requires durable walkthrough history.")
			return
		}
		var job Job
		var err error
		if r.Method == http.MethodPost {
			if !preview.ValidIdentity(r.PathValue("owner"), r.PathValue("name")) {
				fail(400, "Invalid repository identity.")
				return
			}
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, 1024)
				var body map[string]json.RawMessage
				decoder := json.NewDecoder(r.Body)
				decodeErr := decoder.Decode(&body)
				if decodeErr != nil && !errors.Is(decodeErr, io.EOF) {
					fail(400, "Expected an empty JSON object.")
					return
				}
				if decodeErr == nil && body == nil {
					fail(400, "Expected an empty JSON object.")
					return
				}
				if len(body) != 0 {
					fail(400, "No generation options are accepted.")
					return
				}
				if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
					fail(400, "Expected one empty JSON object.")
					return
				}
			}
			job, err = s.Start(r.Context(), r.PathValue("owner"), r.PathValue("name"))
		} else {
			job, err = s.Get(r.Context(), r.PathValue("id"))
		}
		if r.Context().Err() != nil {
			return
		}
		if err != nil {
			var scheduled *githubclient.ScheduleError
			if errors.As(err, &scheduled) {
				w.Header().Set("Retry-After", strconv.Itoa(scheduled.RetrySeconds()))
				fail(503, "GitHub temporarily unavailable.")
				return
			}
			var admissionErr *AdmissionError
			if errors.As(err, &admissionErr) {
				status := http.StatusTooManyRequests
				if admissionErr.Capacity {
					status = http.StatusServiceUnavailable
				}
				retry := int((admissionErr.RetryAfter + time.Second - 1) / time.Second)
				w.Header().Set("Retry-After", strconv.Itoa(retry))
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "Walkthrough admission is temporarily limited.", "code": admissionErr.Code})
				return
			}
			switch {
			case errors.Is(err, ErrJobsBusy):
				w.Header().Set("Retry-After", "2")
				fail(503, "Walkthrough capacity is busy.")
			case errors.Is(err, ErrJobUnavailable), errors.Is(err, githubclient.ErrNotFound), errors.Is(err, ErrSourceUnavailable):
				fail(404, "Walkthrough unavailable.")
			default:
				fail(503, "Walkthrough generation is temporarily unavailable.")
			}
			return
		}
		encoded, err := encodeReceiptResponse(job)
		if err != nil {
			fail(http.StatusServiceUnavailable, "Walkthrough generation is temporarily unavailable.")
			return
		}
		// Hash and write the same complete pre-compression buffer, including its
		// newline. This proves payload completeness, not durable-key capability.
		digest := sha256.Sum256(encoded)
		w.Header().Set(receiptPayloadDigestHeader, hex.EncodeToString(digest[:]))
		w.Header().Set("Content-Length", strconv.Itoa(len(encoded)))
		status := http.StatusOK
		if r.Method == http.MethodPost && job.State != "ready" {
			status = http.StatusAccepted
		}
		w.WriteHeader(status)
		_, _ = w.Write(encoded)
	})
}
