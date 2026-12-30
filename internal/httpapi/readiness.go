package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// DefaultReadinessTimeout bounds how long GET /readyz waits for dependency
// checks before reporting them not ready.
const DefaultReadinessTimeout = 2 * time.Second

// ReadinessCheck is one dependency probe. Check must return nil when the
// dependency is usable and an error otherwise.
type ReadinessCheck struct {
	Name  string
	Check func(context.Context) error
}

// ReadinessConfig configures the GET /readyz handler. Zero Timeout uses
// DefaultReadinessTimeout.
type ReadinessConfig struct {
	Checks  []ReadinessCheck
	Timeout time.Duration
}

type dependencyStatus struct {
	Name  string `json:"name"`
	Ready bool   `json:"ready"`
	Error string `json:"error,omitempty"`
}

func evaluateReadiness(parent context.Context, cfg ReadinessConfig) (readinessResponse, []dependencyStatus) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultReadinessTimeout
	}
	type checkResult struct {
		index int
		err   error
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	results := make(chan checkResult, len(cfg.Checks))
	pending := 0
	for i, check := range cfg.Checks {
		if check.Check == nil {
			continue
		}
		pending++
		go func(index int, fn func(context.Context) error) {
			results <- checkResult{index: index, err: runReadinessCheck(ctx, fn)}
		}(i, check.Check)
	}

	errs := make([]error, len(cfg.Checks))
	completed := make([]bool, len(cfg.Checks))
	for pending > 0 {
		select {
		case res := <-results:
			errs[res.index] = res.err
			completed[res.index] = true
			pending--
		case <-ctx.Done():
			for i, check := range cfg.Checks {
				if check.Check != nil && !completed[i] && errs[i] == nil {
					errs[i] = ctx.Err()
				}
			}
			pending = 0
		}
	}

	reasons := make([]string, 0, len(cfg.Checks))
	dependencies := make([]dependencyStatus, 0, len(cfg.Checks))
	for i, check := range cfg.Checks {
		if check.Check == nil {
			continue
		}
		dependency := dependencyStatus{Name: check.Name, Ready: errs[i] == nil}
		if errs[i] != nil {
			dependency.Error = errs[i].Error()
			reasons = append(reasons, fmt.Sprintf("%s: %v", check.Name, errs[i]))
		}
		dependencies = append(dependencies, dependency)
	}
	if len(reasons) > 0 {
		return readinessResponse{Status: "not_ready", Reasons: reasons}, dependencies
	}
	return readinessResponse{Status: "ready"}, dependencies
}

// ReadinessHandler returns the dependency-aware readiness handler. It answers
// 200 with {"status":"ready"} when every check succeeds and 503 with
// {"status":"not_ready","reasons":[...]} when one or more fail. The handler
// never exits the process and panics inside a check are reported as failures,
// so a dependency outage cannot take down liveness.
func ReadinessHandler(cfg ReadinessConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		response, _ := evaluateReadiness(r.Context(), cfg)
		status := http.StatusOK
		if response.Status != "ready" {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, response)
	}
}

func runReadinessCheck(ctx context.Context, check func(context.Context) error) (err error) {
	defer func() {
		if recover() != nil {
			err = fmt.Errorf("readiness check panicked")
		}
	}()
	return check(ctx)
}

type readinessResponse struct {
	Status  string   `json:"status"`
	Reasons []string `json:"reasons,omitempty"`
}
