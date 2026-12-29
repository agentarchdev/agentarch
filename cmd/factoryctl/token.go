package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// runToken acquires an OAuth 2.0 access token from an OIDC provider using
// client credentials or a refresh token. It is a local client helper: the
// control plane only verifies the resulting bearer JWT.
func runToken(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("token", flag.ContinueOnError)
	flags.SetOutput(stderr)
	issuer := flags.String("issuer", "", "OIDC issuer URL (used to discover the token endpoint)")
	tokenURL := flags.String("token-url", "", "explicit OAuth token endpoint URL")
	clientID := flags.String("client-id", "", "OAuth client id")
	clientSecretEnv := flags.String("client-secret-env", "OIDC_CLIENT_SECRET", "environment variable holding the client secret")
	refreshTokenEnv := flags.String("refresh-token-env", "", "environment variable holding a refresh token; enables refresh_token grant")
	scope := flags.String("scope", "", "space-separated scopes to request, for example \"agentarch:read agentarch:write\"")
	audience := flags.String("audience", "", "optional audience parameter for providers that require it")
	asJSON := flags.Bool("json", false, "print the token endpoint response JSON instead of only the access token")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	clientIDValue := strings.TrimSpace(*clientID)
	if clientIDValue == "" {
		fmt.Fprintln(stderr, "factoryctl token: --client-id is required")
		return 2
	}
	refreshEnv := strings.TrimSpace(*refreshTokenEnv)
	refreshToken := ""
	if refreshEnv != "" {
		refreshToken = os.Getenv(refreshEnv)
		if refreshToken == "" {
			fmt.Fprintf(stderr, "factoryctl token: token environment variable %q is empty\n", refreshEnv)
			return 1
		}
	}
	secretEnv := strings.TrimSpace(*clientSecretEnv)
	secret := ""
	if secretEnv != "" {
		secret = os.Getenv(secretEnv)
	}
	if refreshEnv == "" && secret == "" {
		if secretEnv == "" {
			fmt.Fprintln(stderr, "factoryctl token: --client-secret-env is required for client credentials")
		} else {
			fmt.Fprintf(stderr, "factoryctl token: token environment variable %q is empty\n", secretEnv)
		}
		return 1
	}
	endpoint, err := resolveTokenEndpoint(*issuer, *tokenURL)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl token: %v\n", err)
		return 1
	}

	form := url.Values{}
	form.Set("client_id", clientIDValue)
	if secret != "" {
		form.Set("client_secret", secret)
	}
	if refreshToken != "" {
		form.Set("grant_type", "refresh_token")
		form.Set("refresh_token", refreshToken)
	} else {
		form.Set("grant_type", "client_credentials")
	}
	if value := strings.TrimSpace(*scope); value != "" {
		form.Set("scope", value)
	}
	if value := strings.TrimSpace(*audience); value != "" {
		form.Set("audience", value)
	}
	request, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl token: %v\n", err)
		return 1
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 15 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl token: request failed: %v\n", err)
		return 1
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		fmt.Fprintf(stderr, "factoryctl token: read response: %v\n", err)
		return 1
	}
	var payload struct {
		AccessToken  string `json:"access_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
		RefreshToken string `json:"refresh_token"`
		Scope        string `json:"scope"`
		Error        string `json:"error"`
		ErrorDesc    string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		fmt.Fprintf(stderr, "factoryctl token: decode response: %d %s\n", response.StatusCode, http.StatusText(response.StatusCode))
		return 1
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		detail := strings.TrimSpace(payload.Error)
		if desc := strings.TrimSpace(payload.ErrorDesc); desc != "" {
			if detail == "" {
				detail = desc
			} else {
				detail += ": " + desc
			}
		}
		if detail == "" {
			detail = http.StatusText(response.StatusCode)
		}
		fmt.Fprintf(stderr, "factoryctl token: token endpoint refused the request (%d): %s\n", response.StatusCode, detail)
		return 1
	}
	if strings.TrimSpace(payload.AccessToken) == "" {
		fmt.Fprintln(stderr, "factoryctl token: token endpoint returned no access_token")
		return 1
	}
	if payload.TokenType != "" && !strings.EqualFold(payload.TokenType, "Bearer") {
		fmt.Fprintf(stderr, "factoryctl token: unsupported token_type %q\n", payload.TokenType)
		return 1
	}
	if *asJSON {
		if err := json.NewEncoder(stdout).Encode(payload); err != nil {
			fmt.Fprintf(stderr, "factoryctl token: write response: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintln(stdout, payload.AccessToken)
	return 0
}

func resolveTokenEndpoint(issuer, explicit string) (string, error) {
	if value := strings.TrimSpace(explicit); value != "" {
		return validateTokenEndpoint(value)
	}
	rawIssuer := strings.TrimSpace(issuer)
	if rawIssuer == "" {
		return "", errors.New("--issuer or --token-url is required")
	}
	parsedIssuer, err := url.Parse(rawIssuer)
	if err != nil || parsedIssuer.Scheme == "" || parsedIssuer.Host == "" ||
		(parsedIssuer.Scheme != "http" && parsedIssuer.Scheme != "https") {
		return "", errors.New("invalid --issuer: must be an absolute http or https URL")
	}
	if parsedIssuer.RawQuery != "" || parsedIssuer.Fragment != "" || parsedIssuer.User != nil {
		return "", errors.New("invalid --issuer: must not contain credentials, query, or fragment")
	}
	if err := allowTokenEndpointOrigin(parsedIssuer); err != nil {
		return "", err
	}
	discoveryURL := strings.TrimRight(rawIssuer, "/") + "/.well-known/openid-configuration"
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 3 {
				return errors.New("too many redirects")
			}
			if req.URL.Host != parsedIssuer.Host || req.URL.Scheme != parsedIssuer.Scheme {
				return errors.New("redirect left the issuer origin")
			}
			return nil
		},
	}
	response, err := client.Get(discoveryURL)
	if err != nil {
		return "", fmt.Errorf("discover token endpoint: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 256<<10))
	if err != nil {
		return "", fmt.Errorf("read discovery document: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("discovery returned %d", response.StatusCode)
	}
	var document struct {
		Issuer        string `json:"issuer"`
		TokenEndpoint string `json:"token_endpoint"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return "", errors.New("discovery document is not valid JSON")
	}
	if strings.TrimSpace(document.Issuer) != "" &&
		strings.TrimRight(document.Issuer, "/") != strings.TrimRight(rawIssuer, "/") {
		return "", errors.New("discovery issuer does not match --issuer")
	}
	endpoint, err := validateTokenEndpoint(document.TokenEndpoint)
	if err != nil {
		return "", fmt.Errorf("discovery token_endpoint: %w", err)
	}
	parsedEndpoint, _ := url.Parse(endpoint)
	if parsedEndpoint.Host != parsedIssuer.Host || parsedEndpoint.Scheme != parsedIssuer.Scheme {
		return "", errors.New("discovery token_endpoint is not on the issuer origin")
	}
	return endpoint, nil
}

func validateTokenEndpoint(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", errors.New("token endpoint is empty")
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", errors.New("token endpoint must be an absolute http or https URL")
	}
	if parsed.User != nil {
		return "", errors.New("token endpoint must not contain credentials")
	}
	if err := allowTokenEndpointOrigin(parsed); err != nil {
		return "", err
	}
	return value, nil
}

func allowTokenEndpointOrigin(parsed *url.URL) error {
	if parsed.Scheme == "https" {
		return nil
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return nil
	}
	return errors.New("plain http token endpoints are allowed only for localhost")
}
