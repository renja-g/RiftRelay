package limiter

import (
	"container/heap"
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/renja-g/RiftRelay/internal/httputil"
)

const idleTimerWindow = 24 * time.Hour

type Limiter struct {
	cfg       Config
	admitCh   chan *admitRequest
	observeCh chan Observation
	closeCh   chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once

	// serviceBlockedUntil holds service and server limit pauses by serviceOf key.
	// Only the loop goroutine touches it.
	serviceBlockedUntil map[string]time.Time
}

func New(cfg Config) (*Limiter, error) {
	if cfg.KeyCount <= 0 {
		return nil, fmt.Errorf("KeyCount must be > 0")
	}
	if cfg.AutomaticKeyCount == 0 {
		cfg.AutomaticKeyCount = cfg.KeyCount
	}
	if cfg.AutomaticKeyCount < 0 || cfg.AutomaticKeyCount > cfg.KeyCount {
		return nil, fmt.Errorf("AutomaticKeyCount must be between 1 and KeyCount")
	}
	if cfg.QueueCapacity <= 0 {
		return nil, fmt.Errorf("QueueCapacity must be > 0")
	}
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	if err := validateRateBudgets(cfg.RateBudgets); err != nil {
		return nil, err
	}

	l := &Limiter{
		cfg:       cfg,
		admitCh:   make(chan *admitRequest),
		observeCh: make(chan Observation, 4096),
		closeCh:   make(chan struct{}),
		doneCh:    make(chan struct{}),

		serviceBlockedUntil: make(map[string]time.Time),
	}
	go l.loop()

	return l, nil
}

func (l *Limiter) Admit(ctx context.Context, admission Admission) (Ticket, error) {
	admission.BudgetID = normalizeBudgetID(admission.BudgetID)
	if admission.Region == "" || admission.Bucket == "" {
		return Ticket{}, &RejectedError{Reason: "invalid_route"}
	}
	if admission.TokenIndex != nil && (*admission.TokenIndex < 0 || *admission.TokenIndex >= l.cfg.KeyCount) {
		return Ticket{}, &RejectedError{Reason: "invalid_token_index"}
	}
	budgetShare, ok := l.cfg.budgetShare(admission.BudgetID, admission.Bucket)
	if !ok {
		return Ticket{}, &RejectedError{Reason: "invalid_budget"}
	}

	req := &admitRequest{
		ctx:         ctx,
		admission:   admission,
		budgetShare: budgetShare,
		received:    l.cfg.Clock.Now(),
		resp:        make(chan admitResponse, 1),
	}

	select {
	case l.admitCh <- req:
	case <-ctx.Done():
		return Ticket{}, ctx.Err()
	case <-l.doneCh:
		return Ticket{}, &RejectedError{Reason: "shutting_down"}
	}

	select {
	case out := <-req.resp:
		return out.ticket, out.err
	case <-ctx.Done():
		return Ticket{}, ctx.Err()
	case <-l.doneCh:
		return Ticket{}, &RejectedError{Reason: "shutting_down"}
	}
}

func (l *Limiter) Observe(observation Observation) {
	select {
	case l.observeCh <- observation:
	case <-l.doneCh:
	}
}

func (l *Limiter) Close() error {
	l.closeOnce.Do(func() {
		close(l.closeCh)
	})
	<-l.doneCh
	return nil
}

func (l *Limiter) loop() {
	defer close(l.doneCh)

	keys := make([]keyState, l.cfg.KeyCount)
	defaultApp := parseRateHeader(l.cfg.DefaultAppLimits, "")
	for i := range keys {
		keys[i] = newKeyState(defaultApp)
	}

	buckets := make(map[string]*bucketQueue)
	regionIndex := make(map[string][]*bucketQueue)
	wakeups := make(wakeHeap, 0)
	heap.Init(&wakeups)

	timer := time.NewTimer(idleTimerWindow)
	defer timer.Stop()

	for {
		nextWake := idleTimerWindow
		if len(wakeups) > 0 {
			now := l.cfg.Clock.Now()
			nextWake = wakeups[0].wakeAt.Sub(now)
			if nextWake < 0 {
				nextWake = 0
			}
		}
		resetTimer(timer, nextWake)

		select {
		case req := <-l.admitCh:
			l.handleAdmit(req, keys, buckets, regionIndex, &wakeups)
		case obs := <-l.observeCh:
			l.handleObservation(obs, keys, regionIndex, &wakeups)
			// Drain all pending observations before re-entering select.
			l.drainObservations(keys, regionIndex, &wakeups)
		case <-timer.C:
			now := l.cfg.Clock.Now()
			for len(wakeups) > 0 {
				next := wakeups[0]
				if next.wakeAt.After(now) {
					break
				}
				heap.Pop(&wakeups)
				l.dispatch(next, keys, &wakeups)
			}
		case <-l.closeCh:
			for _, bucket := range buckets {
				for req := bucket.dequeueValid(); req != nil; req = bucket.dequeueValid() {
					select {
					case req.resp <- admitResponse{err: &RejectedError{Reason: "shutting_down"}}:
					default:
					}
				}
			}
			return
		}
	}
}

func (l *Limiter) handleAdmit(
	req *admitRequest,
	keys []keyState,
	buckets map[string]*bucketQueue,
	regionIndex map[string][]*bucketQueue,
	wakeups *wakeHeap,
) {
	if req == nil {
		return
	}
	if req.ctx.Err() != nil {
		req.resp <- admitResponse{err: req.ctx.Err()}
		return
	}

	bucket := buckets[req.admission.Bucket]
	if bucket == nil {
		bucket = &bucketQueue{
			region:    req.admission.Region,
			bucket:    req.admission.Bucket,
			service:   serviceOf(req.admission.Bucket),
			heapIndex: -1,
		}
		buckets[req.admission.Bucket] = bucket
		regionIndex[bucket.region] = append(regionIndex[bucket.region], bucket)
	}

	if bucket.depth() >= l.cfg.QueueCapacity {
		now := l.cfg.Clock.Now()
		_, earliest := l.pickKey(now, keys, bucket.region, bucket.bucket, bucket.service, req.admission.Priority, req.admission.TokenIndex, req.admission.BudgetID, req.budgetShare)
		req.resp <- admitResponse{
			err: &RejectedError{
				Reason:     "queue_full",
				RetryAfter: maxDuration(earliest.Sub(now), time.Second),
			},
		}
		return
	}

	bucket.enqueue(req)
	if metrics := l.cfg.Metrics; metrics != nil {
		metrics.ObserveQueueDepth(bucket.bucket, req.admission.Priority, bucket.depth())
	}
	l.dispatch(bucket, keys, wakeups)
}

func (l *Limiter) handleObservation(
	obs Observation,
	keys []keyState,
	regionIndex map[string][]*bucketQueue,
	wakeups *wakeHeap,
) {
	if obs.KeyIndex < 0 || obs.KeyIndex >= len(keys) {
		return
	}
	if obs.Region == "" || obs.Bucket == "" {
		return
	}

	now := l.cfg.Clock.Now()
	var retryAfter *time.Time
	if d, ok := httputil.ParseRetryAfter(obs.Header.Get("Retry-After")); ok {
		t := now.Add(d)
		retryAfter = &t
	}

	limitType := strings.ToLower(strings.TrimSpace(obs.Header.Get("X-Rate-Limit-Type")))
	isRateLimited := obs.StatusCode == http.StatusTooManyRequests
	applyMethodRetry := isRateLimited && limitType == "method"
	applyAppRetry := isRateLimited && limitType == "application"
	// Riot does not document "server", but it behaves like a service limit: it holds every
	// endpoint of one service in the region, for all applications, until a shared reset.
	applyServiceRetry := isRateLimited && (limitType == "service" || limitType == "server")
	applyRegionRetry := isRateLimited && !applyMethodRetry && !applyAppRetry && !applyServiceRetry

	key := &keys[obs.KeyIndex]

	appLimits := parseRateHeader(obs.Header.Get("X-App-Rate-Limit"), obs.Header.Get("X-App-Rate-Limit-Count"))
	methodLimits := parseRateHeader(obs.Header.Get("X-Method-Rate-Limit"), obs.Header.Get("X-Method-Rate-Limit-Count"))

	key.app(obs.Region, now, l.cfg.AdditionalWindow).apply(appLimits, retryAfter, applyAppRetry, now, l.cfg.AdditionalWindow)
	key.method(obs.Bucket).apply(methodLimits, retryAfter, applyMethodRetry, now, l.cfg.AdditionalWindow)
	if applyServiceRetry && retryAfter != nil {
		service := serviceOf(obs.Bucket)
		if retryAfter.After(l.serviceBlockedUntil[service]) {
			l.serviceBlockedUntil[service] = *retryAfter
		}
	}
	if applyRegionRetry {
		// A 429 without a known limit type may come from anything shared across API keys,
		// so conservatively pause all keys in the affected region.
		for i := range keys {
			keys[i].app(obs.Region, now, l.cfg.AdditionalWindow).apply(nil, retryAfter, true, now, l.cfg.AdditionalWindow)
		}
	}

	// An app-limit update can unblock or block multiple buckets in the same region.
	for _, bucket := range regionIndex[obs.Region] {
		l.dispatch(bucket, keys, wakeups)
	}
}

func (l *Limiter) drainObservations(
	keys []keyState,
	regionIndex map[string][]*bucketQueue,
	wakeups *wakeHeap,
) {
	for {
		select {
		case obs := <-l.observeCh:
			l.handleObservation(obs, keys, regionIndex, wakeups)
		default:
			return
		}
	}
}

func (l *Limiter) dispatch(bucket *bucketQueue, keys []keyState, wakeups *wakeHeap) {
	if bucket == nil {
		return
	}

	var skippedHigh []*admitRequest
	var skippedNormal []*admitRequest
	var earliestWake time.Time

	updateWake := func(t time.Time) {
		if !t.IsZero() && (earliestWake.IsZero() || t.Before(earliestWake)) {
			earliestWake = t
		}
	}
	appendSkipped := func(req *admitRequest) {
		if req.admission.Priority == PriorityHigh {
			skippedHigh = append(skippedHigh, req)
		} else {
			skippedNormal = append(skippedNormal, req)
		}
	}

	for {
		req := bucket.dequeueValid()
		if req == nil {
			break
		}

		now := l.cfg.Clock.Now()
		keyIndex, earliest := l.pickKey(now, keys, bucket.region, bucket.bucket, bucket.service, req.admission.Priority, req.admission.TokenIndex, req.admission.BudgetID, req.budgetShare)
		if keyIndex < 0 {
			req.resp <- admitResponse{err: &RejectedError{Reason: "no_available_key", RetryAfter: time.Second}}
			continue
		}

		var cannotServe bool
		var wakeAt time.Time

		if earliest.After(now) {
			cannotServe = true
			wakeAt = earliest
		} else {
			key := &keys[keyIndex]
			if !key.app(bucket.region, now, l.cfg.AdditionalWindow).consume(now, req.admission.BudgetID) ||
				!key.method(bucket.bucket).consume(now, req.admission.BudgetID) {
				cannotServe = true
				wakeAt = now.Add(5 * time.Millisecond)
			}
		}

		if cannotServe {
			updateWake(wakeAt)
			if req.admission.TokenIndex != nil {
				appendSkipped(req)
				continue
			}
			bucket.prepend(req)
			break
		}

		req.resp <- admitResponse{ticket: Ticket{KeyIndex: keyIndex}}
		if metrics := l.cfg.Metrics; metrics != nil {
			metrics.ObserveQueueDepth(bucket.bucket, req.admission.Priority, bucket.depth()+len(skippedHigh)+len(skippedNormal))
		}
	}

	// Restore skipped pinned requests to the front of their respective queues.
	if len(skippedHigh) > 0 {
		bucket.high = append(skippedHigh, bucket.high...)
	}
	if len(skippedNormal) > 0 {
		bucket.normal = append(skippedNormal, bucket.normal...)
	}

	if bucket.depth() == 0 {
		removeWake(wakeups, bucket)
	} else if !earliestWake.IsZero() {
		upsertWake(wakeups, bucket, earliestWake)
	}
}

func (l *Limiter) pickKey(
	now time.Time,
	keys []keyState,
	region string,
	bucket string,
	service string,
	priority Priority,
	forcedTokenIndex *int,
	budgetID string,
	budgetShare float64,
) (int, time.Time) {
	bestIndex := -1
	bestAt := time.Time{}
	bypassPacing := priority == PriorityHigh

	firstKey, lastKey := 0, l.cfg.AutomaticKeyCount
	if forcedTokenIndex != nil {
		firstKey = *forcedTokenIndex
		lastKey = firstKey + 1
	}

	for i := firstKey; i < lastKey; i++ {
		key := &keys[i]
		appAt := key.app(region, now, l.cfg.AdditionalWindow).nextAllowed(now, budgetID, budgetShare, bypassPacing)
		methodAt := key.method(bucket).nextAllowed(now, budgetID, budgetShare, bypassPacing)
		readyAt := appAt
		if methodAt.After(readyAt) {
			readyAt = methodAt
		}
		if serviceAt := l.serviceBlockedUntil[service]; serviceAt.After(readyAt) {
			readyAt = serviceAt
		}

		if bestIndex < 0 || readyAt.Before(bestAt) {
			bestIndex = i
			bestAt = readyAt
		}
	}

	if bestIndex < 0 {
		return -1, now.Add(time.Second)
	}
	return bestIndex, bestAt
}

// serviceOf maps a bucket such as "euw1:lol/league/v4/entries/{queue}/{tier}/{division}"
// to the service Riot limits as a whole, here "euw1:lol/league/v4".
func serviceOf(bucket string) string {
	segments := strings.SplitN(bucket, "/", 4)
	if len(segments) < 4 {
		return bucket
	}
	return strings.Join(segments[:3], "/")
}

func (cfg Config) budgetShare(id, bucket string) (float64, bool) {
	id = normalizeBudgetID(id)
	if id == defaultBudgetID {
		return 1, true
	}

	budget, ok := cfg.RateBudgets[id]
	if !ok || budget.Share <= 0 {
		return 0, false
	}
	if share, ok := budget.BucketShares[bucket]; ok {
		return share, true
	}
	if idx := strings.IndexByte(bucket, ':'); idx >= 0 {
		if share, ok := budget.BucketShares[bucket[idx+1:]]; ok {
			return share, true
		}
	}
	return budget.Share, true
}

func validateRateBudgets(budgets map[string]BudgetConfig) error {
	for id, budget := range budgets {
		if normalizeBudgetID(id) == defaultBudgetID || !validBudgetID(id) {
			return fmt.Errorf("invalid rate budget id %q", id)
		}
		if !validBudgetShare(budget.Share) {
			return fmt.Errorf("rate budget %q share must be > 0 and <= 1", id)
		}
		for bucket, share := range budget.BucketShares {
			if bucket == "" || bucket != strings.TrimSpace(bucket) {
				return fmt.Errorf("rate budget %q has empty bucket override", id)
			}
			if !validBudgetShare(share) {
				return fmt.Errorf("rate budget %q bucket %q share must be > 0 and <= 1", id, bucket)
			}
		}
	}
	return nil
}

func validBudgetID(id string) bool {
	if id == "" || id != strings.TrimSpace(id) {
		return false
	}
	for _, r := range id {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func validBudgetShare(share float64) bool {
	return share > 0 && share <= 1 && !math.IsNaN(share) && !math.IsInf(share, 0)
}

func normalizeBudgetID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return defaultBudgetID
	}
	return id
}

func resetTimer(timer *time.Timer, duration time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	if duration < 0 {
		duration = 0
	}
	timer.Reset(duration)
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}
