package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/credscan"
)

const (
	defaultTraceSpans   = 100
	maxTraceResponse    = 4 << 20
	defaultTraceTimeout = 10 * time.Second
)

type traceSpanView struct {
	Name          string            `json:"name"`
	Service       string            `json:"service,omitempty"`
	SpanID        string            `json:"span_id,omitempty"`
	ParentSpanID  string            `json:"parent_span_id,omitempty"`
	StartTime     time.Time         `json:"start_time"`
	DurationMS    float64           `json:"duration_ms"`
	Status        string            `json:"status,omitempty"`
	StatusMessage string            `json:"status_message,omitempty"`
	Attributes    map[string]string `json:"attributes,omitempty"`
}

type runTraceResponse struct {
	RunID     string          `json:"run_id"`
	TraceID   string          `json:"trace_id"`
	Found     bool            `json:"found"`
	SpanCount int             `json:"span_count"`
	Truncated bool            `json:"truncated,omitempty"`
	Spans     []traceSpanView `json:"spans"`
}

func (h *handlers) runTraceFor(ctx context.Context, runID string) (runTraceResponse, error) {
	runID = strings.TrimSpace(runID)
	if runID == "" || len(runID) > 200 {
		return runTraceResponse{}, errors.New("run_id is required and must be at most 200 characters")
	}
	if h.deps.Projection == nil {
		return runTraceResponse{}, errors.New("the run projection is not configured")
	}
	run, err := h.deps.Projection.Get(ctx, runID)
	if err != nil {
		return runTraceResponse{}, err
	}
	traceID := strings.TrimSpace(run.TraceID)
	if traceID == "" {
		return runTraceResponse{}, errors.New("run has no trace id")
	}
	tempoURL := strings.TrimSpace(h.deps.TempoURL)
	if tempoURL == "" {
		return runTraceResponse{}, errors.New("TEMPO_URL is not configured")
	}
	endpoint := strings.TrimRight(tempoURL, "/") + "/api/traces/" + url.PathEscape(traceID)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return runTraceResponse{}, err
	}
	request.Header.Set("Accept", "application/json")
	timeout := h.deps.TempoTimeout
	if timeout <= 0 {
		timeout = defaultTraceTimeout
	}
	client := &http.Client{Timeout: timeout}
	response, err := client.Do(request)
	if err != nil {
		return runTraceResponse{}, fmt.Errorf("Tempo trace request failed: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxTraceResponse+1))
	if err != nil {
		return runTraceResponse{}, fmt.Errorf("read Tempo trace: %w", err)
	}
	if response.StatusCode == http.StatusNotFound {
		return runTraceResponse{RunID: runID, TraceID: traceID, Found: false, Spans: []traceSpanView{}}, nil
	}
	if response.StatusCode != http.StatusOK {
		return runTraceResponse{}, fmt.Errorf("Tempo returned HTTP %d", response.StatusCode)
	}
	if len(body) > maxTraceResponse {
		return runTraceResponse{}, errors.New("Tempo trace response exceeds 4 MiB")
	}
	summary, err := summarizeTempoTrace(body, runID, traceID)
	if err != nil {
		return runTraceResponse{}, err
	}
	return summary, nil
}

type otlpValue struct {
	StringValue *string `json:"stringValue"`
	IntValue    any     `json:"intValue"`
	DoubleValue any     `json:"doubleValue"`
	BoolValue   *bool   `json:"boolValue"`
}

type otlpAttribute struct {
	Key   string    `json:"key"`
	Value otlpValue `json:"value"`
}

func (a otlpAttribute) text() string {
	if a.Value.StringValue != nil {
		return *a.Value.StringValue
	}
	if a.Value.BoolValue != nil {
		if *a.Value.BoolValue {
			return "true"
		}
		return "false"
	}
	switch value := a.Value.IntValue.(type) {
	case nil:
	case string:
		return value
	case json.Number:
		return value.String()
	case float64:
		return fmt.Sprintf("%.0f", value)
	}
	switch value := a.Value.DoubleValue.(type) {
	case nil:
	case string:
		return value
	case json.Number:
		return value.String()
	case float64:
		return fmt.Sprintf("%g", value)
	}
	return ""
}

type otlpSpan struct {
	TraceID           string          `json:"traceId"`
	SpanID            string          `json:"spanId"`
	ParentSpanID      string          `json:"parentSpanId"`
	Name              string          `json:"name"`
	StartTimeUnixNano any             `json:"startTimeUnixNano"`
	EndTimeUnixNano   any             `json:"endTimeUnixNano"`
	Attributes        []otlpAttribute `json:"attributes"`
	Status            *struct {
		Code    any    `json:"code"`
		Message string `json:"message"`
	} `json:"status"`
}

type otlpScope struct {
	Spans []otlpSpan `json:"spans"`
}

type otlpBatch struct {
	Resource struct {
		Attributes []otlpAttribute `json:"attributes"`
	} `json:"resource"`
	ScopeSpans                  []otlpScope `json:"scopeSpans"`
	InstrumentationLibrarySpans []otlpScope `json:"instrumentationLibrarySpans"`
}

type otlpDocument struct {
	Batches       []otlpBatch `json:"batches"`
	ResourceSpans []otlpBatch `json:"resourceSpans"`
}

func parseUnixNanos(raw any) int64 {
	var text string
	switch value := raw.(type) {
	case string:
		text = strings.TrimSpace(value)
	case json.Number:
		text = value.String()
	case float64:
		return int64(value)
	default:
		return 0
	}
	var parsed int64
	_, _ = fmt.Sscan(text, &parsed)
	return parsed
}

func summarizeTempoTrace(body []byte, runID, traceID string) (runTraceResponse, error) {
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	var document otlpDocument
	if err := decoder.Decode(&document); err != nil {
		return runTraceResponse{}, fmt.Errorf("decode Tempo trace: %w", err)
	}
	batches := document.Batches
	if len(batches) == 0 {
		batches = document.ResourceSpans
	}
	var views []traceSpanView
	for _, batch := range batches {
		service := ""
		for _, attr := range batch.Resource.Attributes {
			if attr.Key == "service.name" {
				service = clipRunes(credscan.Redact(attr.text()), 128)
				break
			}
		}
		scopes := batch.ScopeSpans
		if len(scopes) == 0 {
			scopes = batch.InstrumentationLibrarySpans
		}
		for _, scope := range scopes {
			for _, span := range scope.Spans {
				startNanos := parseUnixNanos(span.StartTimeUnixNano)
				endNanos := parseUnixNanos(span.EndTimeUnixNano)
				view := traceSpanView{
					Name:         clipRunes(credscan.Redact(span.Name), 256),
					Service:      service,
					SpanID:       span.SpanID,
					ParentSpanID: span.ParentSpanID,
					StartTime:    time.Unix(0, startNanos).UTC(),
					DurationMS:   float64(endNanos-startNanos) / 1e6,
				}
				if span.Status != nil {
					view.Status = traceStatus(span.Status.Code)
					view.StatusMessage = clipRunes(credscan.Redact(span.Status.Message), 512)
				}
				attributes := map[string]string{}
				for _, attr := range span.Attributes {
					if !safeTraceAttribute(attr.Key) {
						continue
					}
					if len(attributes) >= 24 {
						break
					}
					value := clipRunes(credscan.Redact(attr.text()), 256)
					if value != "" {
						attributes[attr.Key] = value
					}
				}
				if len(attributes) > 0 {
					view.Attributes = attributes
				}
				views = append(views, view)
			}
		}
	}
	sort.SliceStable(views, func(i, j int) bool {
		if !views[i].StartTime.Equal(views[j].StartTime) {
			return views[i].StartTime.Before(views[j].StartTime)
		}
		return views[i].SpanID < views[j].SpanID
	})
	total := len(views)
	if len(views) > defaultTraceSpans {
		views = views[:defaultTraceSpans]
	}
	if views == nil {
		views = []traceSpanView{}
	}
	return runTraceResponse{
		RunID: runID, TraceID: traceID, Found: total > 0,
		SpanCount: total, Truncated: total > len(views), Spans: views,
	}, nil
}

func traceStatus(raw any) string {
	text := strings.TrimSpace(fmt.Sprint(raw))
	if text == "" || text == "<nil>" {
		return ""
	}
	switch strings.ToUpper(text) {
	case "2", "ERROR", "STATUS_CODE_ERROR":
		return "error"
	case "1", "OK", "STATUS_CODE_OK":
		return "ok"
	default:
		return strings.ToLower(text)
	}
}

func safeTraceAttribute(key string) bool {
	lower := strings.ToLower(key)
	for _, blocked := range []string{"prompt", "completion", "content", "message", "authorization", "cookie", "secret", "token"} {
		if strings.Contains(lower, blocked) && !strings.Contains(lower, "usage") {
			return false
		}
	}
	for _, allowed := range []string{"error", "exception", "status", "result", "reason", "exit", "model", "usage", "agentarch", "http.response.status_code", "rpc.grpc.status_code"} {
		if strings.Contains(lower, allowed) {
			return true
		}
	}
	return false
}
