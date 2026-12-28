package prcomment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type commentServer struct {
	mu       sync.Mutex
	comments []string
	posts    int
	empty    bool
	redirect bool
}

func (s *commentServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.redirect {
		http.Redirect(w, r, "https://example.invalid/elsewhere", http.StatusFound)
		return
	}
	if r.URL.Path != "/repos/o/r/issues/7/comments" {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		items := make([]map[string]any, 0, len(s.comments))
		for _, body := range s.comments {
			items = append(items, map[string]any{"body": body})
		}
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(items)
	case http.MethodPost:
		var body struct {
			Body string `json:"body"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.posts++
		s.comments = append(s.comments, body.Body)
		empty := s.empty
		s.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		if !empty {
			_ = json.NewEncoder(w).Encode(map[string]any{"body": body.Body})
		}
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}
}

func TestCommentPostsMarkerOnceAndConfirmsReadBack(t *testing.T) {
	srv := &commentServer{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	client := NewWithEndpoint(ts.URL, TokenSourceFunc(func(context.Context, string, string) (string, error) { return "tok", nil }), ts.Client())
	ctx := context.Background()
	if err := client.Comment(ctx, "ws", "o/r", 7, "auto-fix started", "pr-fix:o/r#7#abc"); err != nil {
		t.Fatalf("Comment: %v", err)
	}
	if srv.posts != 1 || len(srv.comments) != 1 {
		t.Fatalf("posts=%d comments=%d", srv.posts, len(srv.comments))
	}
	if !strings.Contains(srv.comments[0], "<!-- pr-fix:o/r#7#abc -->") {
		t.Fatalf("posted body lacks marker: %q", srv.comments[0])
	}
	if err := client.Comment(ctx, "ws", "o/r", 7, "auto-fix started", "pr-fix:o/r#7#abc"); err != nil {
		t.Fatalf("second Comment: %v", err)
	}
	if srv.posts != 1 {
		t.Fatalf("marker idempotence failed, posts=%d", srv.posts)
	}
}

func TestCommentAcceptsEmptyCreatedResponseWhenReadBackConfirms(t *testing.T) {
	srv := &commentServer{empty: true}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	client := NewWithEndpoint(ts.URL, TokenSourceFunc(func(context.Context, string, string) (string, error) { return "tok", nil }), ts.Client())
	if err := client.Comment(context.Background(), "ws", "o/r", 7, "body", "marker"); err != nil {
		t.Fatalf("Comment: %v", err)
	}
}

func TestCommentReportsUnconfirmedMarker(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode([]map[string]any{})
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	client := NewWithEndpoint(srv.URL, TokenSourceFunc(func(context.Context, string, string) (string, error) { return "tok", nil }), srv.Client())
	err := client.Comment(context.Background(), "ws", "o/r", 7, "body", "marker")
	if !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("err = %v, want ErrUnconfirmed", err)
	}
}

func TestCommentRefusesRedirectAndBoundsMarker(t *testing.T) {
	srv := httptest.NewServer(&commentServer{redirect: true})
	defer srv.Close()
	client := NewWithEndpoint(srv.URL, TokenSourceFunc(func(context.Context, string, string) (string, error) { return "tok", nil }), srv.Client())
	if err := client.Comment(context.Background(), "ws", "o/r", 7, "body", "marker"); !errors.Is(err, ErrRedirect) {
		t.Fatalf("redirect err = %v, want ErrRedirect", err)
	}

	okSrv := &commentServer{}
	okTS := httptest.NewServer(okSrv)
	defer okTS.Close()
	okClient := NewWithEndpoint(okTS.URL, TokenSourceFunc(func(context.Context, string, string) (string, error) { return "tok", nil }), okTS.Client())
	longBody := strings.Repeat("x", MaxCommentRunes+100)
	if err := okClient.Comment(context.Background(), "ws", "o/r", 7, longBody, "marker-preserved"); err != nil {
		t.Fatalf("Comment long: %v", err)
	}
	if len(okSrv.comments) != 1 || !strings.Contains(okSrv.comments[0], "marker-preserved") {
		t.Fatalf("bounded body lost marker: %q", okSrv.comments[0])
	}
	if len([]rune(okSrv.comments[0])) > MaxCommentRunes {
		t.Fatalf("body length %d exceeds %d", len([]rune(okSrv.comments[0])), MaxCommentRunes)
	}
}

func TestScopeAndPermissionsAreNarrow(t *testing.T) {
	scope, err := ScopeFor("o/r")
	if err != nil {
		t.Fatalf("ScopeFor: %v", err)
	}
	if len(scope.Repositories) != 1 || scope.Repositories[0] != "r" {
		t.Fatalf("repositories = %v", scope.Repositories)
	}
	perms := WritePermissions()
	if len(perms) != 3 || perms["issues"] != "write" || perms["pull_requests"] != "write" || perms["metadata"] != "read" {
		t.Fatalf("permissions = %v", perms)
	}
	if _, ok := perms["contents"]; ok {
		t.Fatalf("contents permission must not be requested")
	}
	if _, err := ScopeFor("not-a-repo"); err == nil {
		t.Fatalf("ScopeFor accepted invalid repository")
	}
}
