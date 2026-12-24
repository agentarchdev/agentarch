package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/agentarchdev/agentarch/internal/board/githubapp"
	"github.com/agentarchdev/agentarch/internal/boardconfig"
)

const maxCodeownersBytes = 64 << 10

type githubCodeownersReader struct {
	credentials boardconfig.K8s
	tokens      *githubapp.Source
	apiURL      string
	client      *http.Client
}

// ReadCodeowners fetches the repository's CODEOWNERS from the standard paths
// using the workspace's board App credential. A missing file is empty text.
func (r *githubCodeownersReader) ReadCodeowners(ctx context.Context, workspace, repository string) (string, error) {
	if r == nil || r.credentials.Client == nil || r.tokens == nil || strings.TrimSpace(r.apiURL) == "" {
		return "", errors.New("codeowners reader is not configured")
	}
	credentials, err := r.credentials.Credentials(ctx, workspace)
	if err != nil {
		return "", err
	}
	token, err := r.tokens.Token(ctx, githubapp.Credentials{
		AppID: credentials.AppID, InstallationID: credentials.InstallationID,
		PrivateKey: credentials.PrivateKey, Token: credentials.Token,
	})
	if err != nil {
		return "", fmt.Errorf("credential for workspace %q: %w", workspace, err)
	}
	client := r.client
	if client == nil {
		client = http.DefaultClient
	}
	for _, path := range []string{".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"} {
		url := strings.TrimRight(r.apiURL, "/") + "/repos/" + strings.TrimSpace(repository) + "/contents/" + path
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Accept", "application/vnd.github.raw+json")
		req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxCodeownersBytes))
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return "", fmt.Errorf("CODEOWNERS read denied for %s: HTTP %d", repository, resp.StatusCode)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("CODEOWNERS read for %s failed: HTTP %d", repository, resp.StatusCode)
		}
		if readErr != nil {
			return "", readErr
		}
		return string(body), nil
	}
	return "", nil
}
