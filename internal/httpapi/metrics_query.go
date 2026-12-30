package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	maxMetricsResponse    = 4 << 20
	maxMetricsQueryLen    = 4096
	maxMetricsRange       = 7 * 24 * time.Hour
	maxMetricsPoints      = 10000
	defaultMetricsLimit   = 100
	maxMetricsLimit       = 500
	defaultMetricsTimeout = 10 * time.Second
)

type metricPoint struct {
	Timestamp float64 `json:"timestamp"`
	Value     string  `json:"value"`
}

type metricSeries struct {
	Metric map[string]string `json:"metric"`
	Value  *metricPoint      `json:"value,omitempty"`
	Values []metricPoint     `json:"values,omitempty"`
}

type metricsQueryResponse struct {
	Query       string         `json:"query"`
	Mode        string         `json:"mode"`
	ResultType  string         `json:"result_type"`
	SeriesCount int            `json:"series_count"`
	Returned    int            `json:"returned"`
	Truncated   bool           `json:"truncated,omitempty"`
	Warnings    []string       `json:"warnings,omitempty"`
	Series      []metricSeries `json:"series"`
}

type promSeries struct {
	Metric map[string]string `json:"metric"`
	Value  []any             `json:"value"`
	Values [][]any           `json:"values"`
}

type promEnvelope struct {
	Status    string   `json:"status"`
	Warnings  []string `json:"warnings"`
	Error     string   `json:"error"`
	ErrorType string   `json:"errorType"`
	Data      struct {
		ResultType string       `json:"resultType"`
		Result     []promSeries `json:"result"`
	} `json:"data"`
}

func parsePromTime(raw string) (time.Time, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return time.Time{}, errors.New("time value is empty")
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed.UTC(), nil
	}
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil || seconds <= 0 {
		return time.Time{}, errors.New("time must be RFC 3339 or positive unix seconds")
	}
	whole := int64(seconds)
	nanos := int64((seconds - float64(whole)) * 1e9)
	return time.Unix(whole, nanos).UTC(), nil
}

func (h *handlers) queryMetricsFor(ctx context.Context, query, rawTime, rawStart, rawEnd, rawStep string, limit int) (metricsQueryResponse, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return metricsQueryResponse{}, errors.New("query is required")
	}
	if len(query) > maxMetricsQueryLen {
		return metricsQueryResponse{}, errors.New("query must be at most 4096 characters")
	}
	if limit == 0 {
		limit = defaultMetricsLimit
	}
	if limit < 1 || limit > maxMetricsLimit {
		return metricsQueryResponse{}, errors.New("limit must be an integer between 1 and 500")
	}
	baseURL := strings.TrimSpace(h.deps.PrometheusURL)
	if baseURL == "" {
		return metricsQueryResponse{}, errors.New("PROMETHEUS_URL is not configured")
	}
	rawTime = strings.TrimSpace(rawTime)
	rawStart = strings.TrimSpace(rawStart)
	rawEnd = strings.TrimSpace(rawEnd)
	rawStep = strings.TrimSpace(rawStep)
	rangeMode := rawStart != "" || rawEnd != "" || rawStep != ""
	if !rangeMode && rawTime != "" {
		parsed, err := parsePromTime(rawTime)
		if err != nil {
			return metricsQueryResponse{}, fmt.Errorf("time: %w", err)
		}
		rawTime = parsed.Format(time.RFC3339Nano)
	}
	if rangeMode && rawTime != "" {
		return metricsQueryResponse{}, errors.New("use time for an instant query, or start/end/step for a range query, not both")
	}
	values := url.Values{}
	values.Set("query", query)
	timeout := h.deps.PrometheusTimeout
	if timeout <= 0 {
		timeout = defaultMetricsTimeout
	}
	values.Set("timeout", fmt.Sprintf("%.0fs", timeout.Seconds()))
	mode := "instant"
	endpoint := strings.TrimRight(baseURL, "/") + "/api/v1/query"
	if rangeMode {
		if rawStart == "" || rawEnd == "" || rawStep == "" {
			return metricsQueryResponse{}, errors.New("start, end, and step are all required for a range query")
		}
		start, err := parsePromTime(rawStart)
		if err != nil {
			return metricsQueryResponse{}, fmt.Errorf("start: %w", err)
		}
		end, err := parsePromTime(rawEnd)
		if err != nil {
			return metricsQueryResponse{}, fmt.Errorf("end: %w", err)
		}
		step, err := time.ParseDuration(rawStep)
		if err != nil || step < time.Second {
			return metricsQueryResponse{}, errors.New("step must be a duration of at least 1s, for example 30s or 5m")
		}
		if !end.After(start) {
			return metricsQueryResponse{}, errors.New("end must be after start")
		}
		if end.Sub(start) > maxMetricsRange {
			return metricsQueryResponse{}, errors.New("range query window must be at most 168h")
		}
		if int64(end.Sub(start)/step)+1 > maxMetricsPoints {
			return metricsQueryResponse{}, errors.New("range query would produce too many points; increase step or shorten the window")
		}
		mode = "range"
		endpoint = strings.TrimRight(baseURL, "/") + "/api/v1/query_range"
		values.Set("start", start.Format(time.RFC3339Nano))
		values.Set("end", end.Format(time.RFC3339Nano))
		values.Set("step", strconv.FormatFloat(step.Seconds(), 'f', -1, 64))
	} else if rawTime != "" {
		values.Set("time", rawTime)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(values.Encode()))
	if err != nil {
		return metricsQueryResponse{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: timeout}
	response, err := client.Do(request)
	if err != nil {
		return metricsQueryResponse{}, fmt.Errorf("Prometheus query failed: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxMetricsResponse+1))
	if err != nil {
		return metricsQueryResponse{}, fmt.Errorf("read Prometheus response: %w", err)
	}
	if len(body) > maxMetricsResponse {
		return metricsQueryResponse{}, errors.New("Prometheus response exceeds 4 MiB")
	}
	var envelope promEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return metricsQueryResponse{}, fmt.Errorf("decode Prometheus response (HTTP %d)", response.StatusCode)
	}
	if response.StatusCode != http.StatusOK || envelope.Status != "success" {
		detail := strings.TrimSpace(envelope.Error)
		if envelope.ErrorType != "" && detail != "" {
			detail = envelope.ErrorType + ": " + detail
		}
		if detail == "" {
			detail = http.StatusText(response.StatusCode)
		}
		return metricsQueryResponse{}, fmt.Errorf("Prometheus query refused (%d): %s", response.StatusCode, detail)
	}
	result := metricsQueryResponse{
		Query: query, Mode: mode, ResultType: envelope.Data.ResultType,
		SeriesCount: len(envelope.Data.Result), Warnings: envelope.Warnings,
		Series: []metricSeries{},
	}
	for _, item := range envelope.Data.Result {
		if len(result.Series) >= limit {
			result.Truncated = true
			continue
		}
		series := metricSeries{Metric: item.Metric}
		if len(item.Value) == 2 {
			timestamp, _ := item.Value[0].(float64)
			value, _ := item.Value[1].(string)
			series.Value = &metricPoint{Timestamp: timestamp, Value: value}
		}
		if len(item.Values) > 0 {
			for _, pair := range item.Values {
				if len(pair) != 2 {
					continue
				}
				timestamp, _ := pair[0].(float64)
				value, _ := pair[1].(string)
				series.Values = append(series.Values, metricPoint{Timestamp: timestamp, Value: value})
			}
		}
		result.Series = append(result.Series, series)
	}
	result.Returned = len(result.Series)
	return result, nil
}
