package handoff

import (
	"context"
	"errors"
	"fmt"
	"io"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
)

// Logs reads the tail of one run pod's log.
type Logs interface {
	Tail(ctx context.Context, pod string, limit int64) (string, error)
}

// PodLogs reads run pod logs through the Kubernetes API. The service account
// needs get on pods/log in the control-plane namespace; nothing else.
type PodLogs struct {
	Client    kubernetes.Interface
	Namespace string
}

// Tail returns at most the last limit bytes of pod's log. The API read is
// bounded to the last 200 lines first, which is far more than the stub runner
// writes; the rolling buffer keeps memory at the requested limit.
func (p PodLogs) Tail(ctx context.Context, pod string, limit int64) (string, error) {
	if p.Client == nil {
		return "", errors.New("pod log client is not configured")
	}
	if p.Namespace == "" {
		return "", errors.New("pod log namespace is empty")
	}
	if pod == "" {
		return "", errors.New("pod name is empty")
	}
	if limit <= 0 {
		return "", fmt.Errorf("pod log limit must be positive, got %d", limit)
	}

	tailLines := int64(200)
	stream, err := p.Client.CoreV1().Pods(p.Namespace).GetLogs(pod, &corev1.PodLogOptions{
		TailLines: &tailLines,
	}).Stream(ctx)
	if err != nil {
		return "", fmt.Errorf("read pod %s/%s log: %w", p.Namespace, pod, err)
	}
	defer stream.Close()

	text, err := tailText(stream, limit)
	if err != nil {
		return "", fmt.Errorf("read pod %s/%s log: %w", p.Namespace, pod, err)
	}
	return text, nil
}

// tailText keeps the last limit bytes of r. It never errors on a short read;
// a read failure is the caller's to report.
func tailText(r io.Reader, limit int64) (string, error) {
	if limit <= 0 {
		return "", fmt.Errorf("tail limit must be positive, got %d", limit)
	}
	buffer := make([]byte, 0, limit)
	chunk := make([]byte, 4096)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			buffer = append(buffer, chunk[:n]...)
			if int64(len(buffer)) > limit {
				buffer = buffer[int64(len(buffer))-limit:]
			}
		}
		if errors.Is(err, io.EOF) {
			return string(buffer), nil
		}
		if err != nil {
			return "", err
		}
	}
}
