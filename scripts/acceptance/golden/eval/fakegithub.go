package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// GitHubRequest is one call the wrapper made to the local fake GitHub API.
type GitHubRequest struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Body   string `json:"body,omitempty"`
}

// FakeGitHub is a local HTTP stand-in for the two pull-request endpoints the
// coding wrapper uses. It never talks to github.com.
type FakeGitHub struct {
	listener net.Listener
	server   *http.Server
	host     string

	mu       sync.Mutex
	requests []GitHubRequest
	nextPR   int
}

// StartFakeGitHub listens on an ephemeral local port. advertise is the host
// the caller uses in URLs: 127.0.0.1 for host-side tests, host.docker.internal
// for a container. The listener binds all interfaces because a container
// reaches the host through the bridge, not the host's loopback interface.
func StartFakeGitHub(advertise string) (*FakeGitHub, error) {
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		return nil, fmt.Errorf("listen for fake GitHub: %w", err)
	}
	if advertise == "" {
		advertise = "127.0.0.1"
	}
	f := &FakeGitHub{listener: listener, host: advertise, nextPR: 1}
	f.server = &http.Server{
		Handler:           http.HandlerFunc(f.handle),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = f.server.Serve(listener) }()
	return f, nil
}

// BaseURL is the REST root the wrapper must use for pull requests.
func (f *FakeGitHub) BaseURL() string {
	return "http://" + net.JoinHostPort(f.host, fmt.Sprint(f.listener.Addr().(*net.TCPAddr).Port))
}

// Requests returns a copy of every request seen so far.
func (f *FakeGitHub) Requests() []GitHubRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]GitHubRequest{}, f.requests...)
}

// Close shuts the server down.
func (f *FakeGitHub) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := f.server.Shutdown(ctx)
	if closeErr := f.listener.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (f *FakeGitHub) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	f.mu.Lock()
	f.requests = append(f.requests, GitHubRequest{Method: r.Method, Path: r.URL.RequestURI(), Body: string(body)})
	f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "[]")
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
		f.mu.Lock()
		number := f.nextPR
		f.nextPR++
		f.mu.Unlock()
		response, _ := json.Marshal(map[string]any{
			"html_url": fmt.Sprintf("https://github.com/golden/fixture/pull/%d", number),
			"number":   number,
			"draft":    true,
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(response)
	default:
		http.NotFound(w, r)
	}
}
