package proxy

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/renja-g/RiftRelay/internal/limiter"
	"github.com/renja-g/RiftRelay/internal/metrics"
	"github.com/renja-g/RiftRelay/internal/router"
)

type authMode uint8

const (
	authModeAPIKey authMode = iota
	authModeBearer
)

var errInvalidAuthorization = errors.New("invalid Authorization header: expected a Bearer token")

type admissionContext struct {
	Region    string
	Bucket    string
	BudgetID  string
	KeyIndex  int
	Priority  string
	AuthMode  authMode
	StartedAt time.Time
	// Retry admits a retried request on the key the original was admitted to.
	Retry limiter.Admission
}

type admissionContextKey struct{}

func withAdmission(ctx context.Context, info admissionContext) context.Context {
	return context.WithValue(ctx, admissionContextKey{}, info)
}

func admissionFromContext(ctx context.Context) (admissionContext, bool) {
	info, ok := ctx.Value(admissionContextKey{}).(admissionContext)
	return info, ok
}

func admissionMiddleware(
	l *limiter.Limiter,
	m *metrics.Collector,
	timeout time.Duration,
	automaticTokenCount int,
) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			info, ok := router.PathFromContext(r.Context())
			if !ok {
				http.Error(w, "invalid route context", http.StatusBadRequest)
				return
			}

			priority := limiter.PriorityNormal
			if strings.EqualFold(r.Header.Get("X-Priority"), "high") {
				priority = limiter.PriorityHigh
			}

			budgetID := strings.TrimSpace(r.Header.Get("X-Rate-Budget"))
			if strings.EqualFold(budgetID, "default") {
				budgetID = ""
			}
			budgetLabel := admissionBudgetLabel(budgetID)

			authMode, err := authModeFromHeader(r.Header)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			var tokenIndex *int
			if val := r.Header.Get("X-Riot-Token-Index"); val != "" {
				parsed, err := strconv.Atoi(val)
				if err != nil {
					http.Error(w, "invalid X-Riot-Token-Index: must be a number", http.StatusBadRequest)
					return
				}
				if parsed < 0 {
					http.Error(w, "invalid X-Riot-Token-Index: must be >= 0", http.StatusBadRequest)
					return
				}
				tokenIndex = &parsed
			}
			if authMode == authModeBearer && (tokenIndex == nil || *tokenIndex < automaticTokenCount) {
				http.Error(w, "bearer requests require a pinned X-Riot-Token-Index", http.StatusBadRequest)
				return
			}

			admitCtx := r.Context()
			cancel := func() {}
			if timeout > 0 {
				admitCtx, cancel = context.WithTimeout(admitCtx, timeout)
			}
			defer cancel()

			start := time.Now()
			ticket, err := l.Admit(admitCtx, limiter.Admission{
				Region:     info.Region,
				Bucket:     info.Bucket,
				BudgetID:   budgetID,
				Priority:   priority,
				TokenIndex: tokenIndex,
			})
			waitDuration := time.Since(start)

			if err != nil {
				if rejected, ok := err.(*limiter.RejectedError); ok {
					if rejected.Reason == "invalid_token_index" {
						http.Error(w, "invalid X-Riot-Token-Index: index out of range", http.StatusBadRequest)
						return
					}
					if rejected.Reason == "invalid_budget" {
						http.Error(w, "unknown X-Rate-Budget", http.StatusBadRequest)
						return
					}
				}

				if m != nil {
					reason := "rejected"
					if rejected, ok := err.(*limiter.RejectedError); ok {
						if rejected.Reason == "shutting_down" {
							reason = "shutting_down"
						} else {
							reason = "rejected_" + rejected.Reason
						}
					} else if err == context.DeadlineExceeded || err == context.Canceled {
						reason = "rejected_timeout"
					}
					m.ObserveAdmissionResult(reason, info.Region, info.Bucket, priority.String(), budgetLabel)
					m.ObserveQueueWait(info.Bucket, priority, budgetLabel, waitDuration)
				}
				log.Printf("admission_reject region=%s bucket=%s priority=%s err=%v", info.Region, info.Bucket, priority.String(), err)

				retryAfter := time.Second
				if rejected, ok := err.(*limiter.RejectedError); ok && rejected.RetryAfter > 0 {
					retryAfter = rejected.RetryAfter
				}

				w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Round(time.Second).Seconds())))
				http.Error(w, "request rejected by admission control", http.StatusTooManyRequests)
				return
			}

			if m != nil {
				m.ObserveQueueWait(info.Bucket, priority, budgetLabel, waitDuration)
				m.ObserveAdmissionResult("allowed", info.Region, info.Bucket, priority.String(), budgetLabel)
			}

			ctx := withAdmission(r.Context(), admissionContext{
				Region:    info.Region,
				Bucket:    info.Bucket,
				BudgetID:  budgetLabel,
				KeyIndex:  ticket.KeyIndex,
				Priority:  priority.String(),
				AuthMode:  authMode,
				StartedAt: time.Now(), // Captured after admission so upstream_duration excludes queue wait
				Retry: limiter.Admission{
					Region:     info.Region,
					Bucket:     info.Bucket,
					BudgetID:   budgetID,
					Priority:   priority,
					TokenIndex: &ticket.KeyIndex,
				},
			})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func authModeFromHeader(header http.Header) (authMode, error) {
	values := header.Values("Authorization")
	if len(values) == 0 {
		return authModeAPIKey, nil
	}
	if len(values) != 1 {
		return authModeAPIKey, errInvalidAuthorization
	}

	value := strings.TrimSpace(values[0])
	scheme, credentials, ok := strings.Cut(value, " ")
	credentials = strings.TrimSpace(credentials)
	if !ok || !strings.EqualFold(scheme, "Bearer") || credentials == "" || strings.ContainsAny(credentials, " \t\r\n") {
		return authModeAPIKey, errInvalidAuthorization
	}

	return authModeBearer, nil
}

func admissionBudgetLabel(budgetID string) string {
	budgetID = strings.TrimSpace(budgetID)
	if budgetID == "" {
		return "default"
	}
	return budgetID
}
