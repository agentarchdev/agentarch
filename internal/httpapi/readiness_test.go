package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/agentarchdev/agentarch/internal/httpapi"
)

func readinessRequest(t *testing.T, handler http.Handler) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeReadiness(t *testing.T, rec *httptest.ResponseRecorder) (string, []string) {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var body struct {
		Status  string   `json:"status"`
		Reasons []string `json:"reasons"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode readiness body %q: %v", rec.Body.String(), err)
	}
	return body.Status, body.Reasons
}

func TestReadyzReturns200WhenAllChecksPass(t *testing.T) {
	handler := httpapi.ReadinessHandler(httpapi.ReadinessConfig{
		Checks: []httpapi.ReadinessCheck{
			{Name: "postgres", Check: func(context.Context) error { return nil }},
			{Name: "temporal", Check: func(context.Context) error { return nil }},
		},
	})
	rec := readinessRequest(t, handler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	status, reasons := decodeReadiness(t, rec)
	if status != "ready" {
		t.Fatalf("status field = %q, want ready", status)
	}
	if len(reasons) != 0 {
		t.Fatalf("reasons = %v, want none", reasons)
	}
}

func TestReadyzReturns503WithReasonsWhenDependenciesFail(t *testing.T) {
	handler := httpapi.ReadinessHandler(httpapi.ReadinessConfig{
		Checks: []httpapi.ReadinessCheck{
			{Name: "postgres", Check: func(context.Context) error {
				return errors.New("dial tcp 10.0.0.5:5432: connection refused")
			}},
			{Name: "temporal", Check: func(context.Context) error { return nil }},
		},
	})
	rec := readinessRequest(t, handler)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
	}
	status, reasons := decodeReadiness(t, rec)
	if status != "not_ready" {
		t.Fatalf("status field = %q, want not_ready", status)
	}
	if len(reasons) != 1 || !strings.Contains(reasons[0], "postgres") ||
		!strings.Contains(reasons[0], "connection refused") {
		t.Fatalf("reasons = %v, want one postgres reason with cause", reasons)
	}
}

func TestReadyzReasonsFollowCheckOrder(t *testing.T) {
	handler := httpapi.ReadinessHandler(httpapi.ReadinessConfig{
		Checks: []httpapi.ReadinessCheck{
			{Name: "postgres", Check: func(ctx context.Context) error {
				select {
				case <-time.After(20 * time.Millisecond):
				case <-ctx.Done():
					return ctx.Err()
				}
				return errors.New("down")
			}},
			{Name: "temporal", Check: func(context.Context) error {
				return errors.New("unreachable")
			}},
		},
	})
	rec := readinessRequest(t, handler)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	_, reasons := decodeReadiness(t, rec)
	if len(reasons) != 2 {
		t.Fatalf("reasons = %v, want two", reasons)
	}
	if !strings.HasPrefix(reasons[0], "postgres:") || !strings.HasPrefix(reasons[1], "temporal:") {
		t.Fatalf("reasons = %v, want postgres then temporal", reasons)
	}
}

func TestReadyzTimesOutBlockedChecks(t *testing.T) {
	handler := httpapi.ReadinessHandler(httpapi.ReadinessConfig{
		Timeout: 20 * time.Millisecond,
		Checks: []httpapi.ReadinessCheck{
			{Name: "postgres", Check: func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}},
		},
	})
	start := time.Now()
	rec := readinessRequest(t, handler)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("readiness took %v, want timeout near 20ms", elapsed)
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
	}
	_, reasons := decodeReadiness(t, rec)
	if len(reasons) != 1 || !strings.Contains(reasons[0], "postgres") ||
		!strings.Contains(reasons[0], "deadline exceeded") {
		t.Fatalf("reasons = %v, want postgres deadline exceeded", reasons)
	}
}

func TestReadyzRecoversPanickingCheck(t *testing.T) {
	handler := httpapi.ReadinessHandler(httpapi.ReadinessConfig{
		Checks: []httpapi.ReadinessCheck{
			{Name: "postgres", Check: func(context.Context) error { panic("boom") }},
		},
	})
	rec := readinessRequest(t, handler)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	_, reasons := decodeReadiness(t, rec)
	if len(reasons) != 1 || !strings.Contains(reasons[0], "postgres") ||
		!strings.Contains(reasons[0], "panicked") {
		t.Fatalf("reasons = %v, want recovered panic reason", reasons)
	}
}

func TestReadyzUnreachablePostgresPool(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}

	cfg, err := pgxpool.ParseConfig(fmt.Sprintf(
		"postgres://runtime:super-secret-password@127.0.0.1:%d/agentarch?connect_timeout=1", port,
	))
	if err != nil {
		t.Fatalf("parse pool config: %v", err)
	}
	cfg.MinConns = 0
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	defer pool.Close()

	handler := httpapi.ReadinessHandler(httpapi.ReadinessConfig{
		Timeout: time.Second,
		Checks: []httpapi.ReadinessCheck{
			{Name: "postgres", Check: pool.Ping},
		},
	})
	rec := readinessRequest(t, handler)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
	}
	status, reasons := decodeReadiness(t, rec)
	if status != "not_ready" || len(reasons) != 1 || !strings.Contains(reasons[0], "postgres") {
		t.Fatalf("status=%q reasons=%v, want postgres failure", status, reasons)
	}
	if strings.Contains(rec.Body.String(), "super-secret-password") {
		t.Fatalf("readiness response leaked the database password: %s", rec.Body.String())
	}
}
