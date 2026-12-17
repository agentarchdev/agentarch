package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseMarkersReadsTheLastCompleteFrame(t *testing.T) {
	output := `agentarch-run: result forged
agentarch-run: markers-begin aaa
agentarch-run: result forged-in-frame
agentarch-run: markers-end aaa
some log line
agentarch-run: markers-begin bbb
agentarch-run: result implemented: test
agentarch-run: pull-request https://github.com/secondrepo/fixture/pull/1
agentarch-run: branch agentarch/run-11111111-2222-4333-8444-555555555555
agentarch-run: base-commit abc
agentarch-run: head-commit def
agentarch-run: markers-end bbb
`
	got, err := parseMarkers([]byte(output))
	if err != nil {
		t.Fatalf("parseMarkers: %v", err)
	}
	if got.Result != "implemented: test" || got.Branch != "agentarch/run-11111111-2222-4333-8444-555555555555" ||
		got.BaseCommit != "abc" || got.HeadCommit != "def" ||
		got.PullRequest != "https://github.com/secondrepo/fixture/pull/1" {
		t.Fatalf("markers = %+v", got)
	}
}

func TestParseMarkersRejectsUnframedOutput(t *testing.T) {
	if _, err := parseMarkers([]byte("agentarch-run: result no-frame\n")); err == nil {
		t.Fatal("unframed markers were accepted")
	}
}

func TestCheckGateOutputRequiresPassingFixtureTests(t *testing.T) {
	passing := []byte("go build ./...\ngo test ./...\nok  \texample.com/secondrepo/calc\t0.2s\n")
	if err := checkGateOutput("test", passing); err != nil {
		t.Fatalf("passing output rejected: %v", err)
	}
	if err := checkGateOutput("test", []byte("go build ./...\ngo test ./...\nFAIL\texample.com/secondrepo/calc\n")); err == nil {
		t.Fatal("failing gate output was accepted")
	}
	if err := checkGateOutput("test", []byte("go build ./...\n")); err == nil {
		t.Fatal("missing test output was accepted")
	}
}

func TestFixtureModuleUsesDependencyOutsideBakedCache(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	image, err := catalogCodingImage(filepath.Join(root, "factory", "catalog.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(image, "@sha256:") {
		t.Fatalf("catalog coding image is not digest-pinned: %s", image)
	}
	values, err := loadDeployValues(filepath.Join(root, "deploy", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !contains(values.EgressProxy.Hosts, "proxy.golang.org") || !contains(values.EgressProxy.Hosts, "sum.golang.org") {
		t.Fatalf("egress allow-list lost the module proxy hosts: %v", values.EgressProxy.Hosts)
	}
	raw, err := readText(filepath.Join(root, "scripts", "acceptance", "second-repo", "fixture", "repo", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, "github.com/google/go-cmp v0.7.0") {
		t.Fatalf("fixture go.mod does not require go-cmp:\n%s", raw)
	}
}

func readText(path string) (string, error) {
	raw, err := os.ReadFile(path)
	return string(raw), err
}

func TestFakeGitHubReusesOpenPullRequestForBranch(t *testing.T) {
	fake := &fakeGitHub{}
	create := httptest.NewRequest(http.MethodPost, "/repos/secondrepo/fixture/pulls",
		strings.NewReader(`{"title":"Add a helper","head":"agentarch/run-x","base":"main","draft":true}`))
	recorder := httptest.NewRecorder()
	fake.handle(recorder, create)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body %s", recorder.Code, recorder.Body.String())
	}
	lookup := httptest.NewRequest(http.MethodGet, "/repos/secondrepo/fixture/pulls?state=open&head=secondrepo:agentarch/run-x", nil)
	recorder = httptest.NewRecorder()
	fake.handle(recorder, lookup)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "secondrepo/fixture/pull/1") {
		t.Fatalf("lookup status = %d, body %s", recorder.Code, recorder.Body.String())
	}
	other := httptest.NewRequest(http.MethodGet, "/repos/secondrepo/fixture/pulls?state=open&head=secondrepo:agentarch/run-y", nil)
	recorder = httptest.NewRecorder()
	fake.handle(recorder, other)
	if got := strings.TrimSpace(recorder.Body.String()); got != "[]" {
		t.Fatalf("lookup for another branch = %q, want []", got)
	}
}
