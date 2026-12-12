package handoff

import (
	"context"
	"errors"
	"fmt"
	"io"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
)

// LogChunk is one bounded read of a run pod's log. Truncated reports that
// older bytes existed and were dropped, so a missing marker may be outside
// the read rather than absent from the log.
type LogChunk struct {
	Text      string
	Truncated bool
}

// Logs reads bounded head and tail chunks of one run pod's log.
//
// The head is read separately because the runner writes the trace line first:
// a long log's tail cannot contain it. The tail carries the completion, which
// is the last thing the runner prints before its span result.
type Logs interface {
	Head(ctx context.Context, pod string, limit int64) (LogChunk, error)
	Tail(ctx context.Context, pod string, limit int64) (LogChunk, error)
}

// PodLogs reads run pod logs through the Kubernetes API. The service account
// needs get on pods/log in the control-plane namespace; nothing else.
type PodLogs struct {
	Client    kubernetes.Interface
	Namespace string
}

// Head returns the first limit bytes of pod's log. It asks for one extra byte
// so it can report whether the log continued past the bound.
func (p PodLogs) Head(ctx context.Context, pod string, limit int64) (LogChunk, error) {
	if err := p.check(pod, limit); err != nil {
		return LogChunk{}, err
	}
	limitBytes := limit + 1
	stream, err := p.Client.CoreV1().Pods(p.Namespace).GetLogs(pod, &corev1.PodLogOptions{
		LimitBytes: &limitBytes,
	}).Stream(ctx)
	if err != nil {
		return LogChunk{}, fmt.Errorf("read pod %s/%s log head: %w", p.Namespace, pod, err)
	}
	defer stream.Close()

	text, truncated, err := headText(stream, limit)
	if err != nil {
		return LogChunk{}, fmt.Errorf("read pod %s/%s log head: %w", p.Namespace, pod, err)
	}
	return LogChunk{Text: text, Truncated: truncated}, nil
}

// Tail returns at most the last limit bytes of pod's log after the API's last
// 200 lines. The rolling buffer keeps memory at the requested limit and
// reports when older bytes were dropped.
func (p PodLogs) Tail(ctx context.Context, pod string, limit int64) (LogChunk, error) {
	if err := p.check(pod, limit); err != nil {
		return LogChunk{}, err
	}
	tailLines := int64(200)
	stream, err := p.Client.CoreV1().Pods(p.Namespace).GetLogs(pod, &corev1.PodLogOptions{
		TailLines: &tailLines,
	}).Stream(ctx)
	if err != nil {
		return LogChunk{}, fmt.Errorf("read pod %s/%s log tail: %w", p.Namespace, pod, err)
	}
	defer stream.Close()

	text, truncated, err := tailText(stream, limit)
	if err != nil {
		return LogChunk{}, fmt.Errorf("read pod %s/%s log tail: %w", p.Namespace, pod, err)
	}
	return LogChunk{Text: text, Truncated: truncated}, nil
}

func (p PodLogs) check(pod string, limit int64) error {
	if p.Client == nil {
		return errors.New("pod log client is not configured")
	}
	if p.Namespace == "" {
		return errors.New("pod log namespace is empty")
	}
	if pod == "" {
		return errors.New("pod name is empty")
	}
	if limit <= 0 {
		return fmt.Errorf("pod log limit must be positive, got %d", limit)
	}
	return nil
}

// headText returns the first limit bytes of r and whether more followed.
func headText(r io.Reader, limit int64) (string, bool, error) {
	if limit <= 0 {
		return "", false, fmt.Errorf("head limit must be positive, got %d", limit)
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return "", false, err
	}
	if int64(len(data)) > limit {
		return string(data[:limit]), true, nil
	}
	return string(data), false, nil
}

// tailText keeps the last limit bytes of r and reports whether it dropped any.
func tailText(r io.Reader, limit int64) (string, bool, error) {
	if limit <= 0 {
		return "", false, fmt.Errorf("tail limit must be positive, got %d", limit)
	}
	buffer := make([]byte, 0, limit)
	chunk := make([]byte, 4096)
	truncated := false
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			buffer = append(buffer, chunk[:n]...)
			if int64(len(buffer)) > limit {
				buffer = buffer[int64(len(buffer))-limit:]
				truncated = true
			}
		}
		if errors.Is(err, io.EOF) {
			return string(buffer), truncated, nil
		}
		if err != nil {
			return "", false, err
		}
	}
}
