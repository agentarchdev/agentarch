// Command prod-core-fixtures provides the external service fixtures used by
// the production-profile install acceptance (scripts/acceptance/prod-core-install.sh).
//
// It has three modes:
//
//   - serve: one process providing an OIDC issuer over TLS (discovery + JWKS),
//     a LiteLLM-compatible management API (/key/generate, /key/info,
//     /key/delete, /spend/logs), an OpenAI-compatible model gateway
//     (/v1/chat/completions, /v1/models), an OTLP/HTTP receiver (/v1/traces,
//     /v1/metrics and /v1/logs) that counts requests and payload bytes without
//     parsing spans, and /admin/stats for assertions. It holds key state in
//     memory so minted keys work at the gateway and were revoked when deleted.
//   - keygen: generates an ES256 signing key and its JWKS document.
//   - mint: signs an OIDC ID token with the given key and claims for the
//     acceptance's positive and negative authentication checks.
//
// Secret values (signing keys, minted tokens, virtual keys) are never logged.
// This is a test fixture, not a production service.
package main

import (
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

var b64 = base64.RawURLEncoding

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "usage: %s serve|keygen|mint [flags]\n", os.Args[0])
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = runServe(os.Args[2:])
	case "keygen":
		err = runKeygen(os.Args[2:])
	case "mint":
		err = runMint(os.Args[2:])
	default:
		err = fmt.Errorf("unknown mode %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", os.Args[1], err)
		os.Exit(1)
	}
}

// ---------- key helpers ----------

func parseECKeyFile(path string) (*ecdsa.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseECKeyPEM(raw)
}

func parseECKeyPEM(raw []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("key is not PEM encoded")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if ec, ok := key.(*ecdsa.PrivateKey); ok {
			return ec, nil
		}
		return nil, errors.New("PKCS#8 key is not ECDSA")
	}
	if key, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	return nil, errors.New("unsupported EC private key encoding")
}

func jwkFromKey(key *ecdsa.PrivateKey, kid string) (map[string]any, error) {
	if key.Curve != elliptic.P256() {
		return nil, errors.New("only P-256 is supported")
	}
	x := make([]byte, 32)
	y := make([]byte, 32)
	key.PublicKey.X.FillBytes(x)
	key.PublicKey.Y.FillBytes(y)
	return map[string]any{
		"kty": "EC",
		"crv": "P-256",
		"use": "sig",
		"alg": "ES256",
		"kid": kid,
		"x":   b64.EncodeToString(x),
		"y":   b64.EncodeToString(y),
	}, nil
}

func runKeygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	keyFile := fs.String("key-file", "", "path to write the EC private key PEM (0600)")
	jwksFile := fs.String("jwks-file", "", "path to write the public JWKS JSON")
	kid := fs.String("kid", "", "key id to publish in the JWKS")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *keyFile == "" || *jwksFile == "" || *kid == "" {
		return errors.New("--key-file, --jwks-file, and --kid are required")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	if err := os.WriteFile(*keyFile, pemBytes, 0o600); err != nil {
		return err
	}
	jwk, err := jwkFromKey(key, *kid)
	if err != nil {
		return err
	}
	doc, err := json.MarshalIndent(map[string]any{"keys": []any{jwk}}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(*jwksFile, append(doc, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("generated key kid=%s\n", *kid)
	return nil
}

func runMint(args []string) error {
	fs := flag.NewFlagSet("mint", flag.ContinueOnError)
	keyFile := fs.String("key-file", "", "EC private key PEM")
	kid := fs.String("kid", "", "key id for the JWT header")
	issuer := fs.String("issuer", "", "iss claim")
	audience := fs.String("audience", "", "aud claim")
	sub := fs.String("sub", "", "sub claim")
	login := fs.String("login", "", "preferred_username claim")
	email := fs.String("email", "", "email claim")
	emailVerified := fs.String("email-verified", "", "email_verified claim: true or false; empty omits it")
	name := fs.String("name", "", "display name claim")
	expSeconds := fs.Int64("exp-seconds", 300, "exp relative to now, in seconds; negative mints an expired token")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *keyFile == "" || *kid == "" || *issuer == "" || *audience == "" || *sub == "" {
		return errors.New("--key-file, --kid, --issuer, --audience, and --sub are required")
	}
	key, err := parseECKeyFile(*keyFile)
	if err != nil {
		return err
	}
	now := time.Now()
	iat := now.Add(-30 * time.Second)
	exp := now.Add(time.Duration(*expSeconds) * time.Second)
	if *expSeconds < 0 {
		iat = now.Add(time.Duration(*expSeconds-300) * time.Second)
	}
	claims := map[string]any{
		"iss": *issuer,
		"sub": *sub,
		"aud": *audience,
		"iat": iat.Unix(),
		"nbf": now.Add(-10 * time.Second).Unix(),
		"exp": exp.Unix(),
	}
	if *login != "" {
		claims["preferred_username"] = *login
	}
	if *email != "" {
		claims["email"] = *email
	}
	if *emailVerified != "" {
		claims["email_verified"] = *emailVerified == "true"
	}
	if *name != "" {
		claims["name"] = *name
	}
	header := map[string]any{"alg": "ES256", "typ": "JWT", "kid": *kid}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		return err
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return err
	}
	signingInput := b64.EncodeToString(headerJSON) + "." + b64.EncodeToString(claimsJSON)
	sum := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	fmt.Println(signingInput + "." + b64.EncodeToString(sig))
	return nil
}

// ---------- fixture service ----------

type keyRecord struct {
	Alias     string  `json:"alias"`
	Status    string  `json:"status"`
	MaxBudget float64 `json:"max_budget"`
}

type fixtureState struct {
	mu             sync.Mutex
	keys           map[string]*keyRecord
	generated      int
	deleted        int
	chatOK         int
	chatRevoked    int
	chatInvalid    int
	otlpRequests   int
	otlpBytes      int64
	oidcDiscovery  int
	oidcJWKS       int
	adminRequests  int
	requestedModel string
}

type statsResponse struct {
	KeyGenerated  int                  `json:"key_generated"`
	KeysDeleted   int                  `json:"keys_deleted"`
	ActiveKeys    int                  `json:"active_keys"`
	ChatOK        int                  `json:"chat_ok"`
	ChatRevoked   int                  `json:"chat_revoked"`
	ChatInvalid   int                  `json:"chat_invalid"`
	OTLPRequests  int                  `json:"otlp_requests"`
	OTLPBytes     int64                `json:"otlp_bytes"`
	OIDCDiscovery int                  `json:"oidc_discovery"`
	OIDCJWKS      int                  `json:"oidc_jwks"`
	Keys          map[string]keyRecord `json:"keys"`
}

func (s *fixtureState) stats() statsResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := statsResponse{
		KeyGenerated:  s.generated,
		KeysDeleted:   s.deleted,
		ChatOK:        s.chatOK,
		ChatRevoked:   s.chatRevoked,
		ChatInvalid:   s.chatInvalid,
		OTLPRequests:  s.otlpRequests,
		OTLPBytes:     s.otlpBytes,
		OIDCDiscovery: s.oidcDiscovery,
		OIDCJWKS:      s.oidcJWKS,
		Keys:          make(map[string]keyRecord, len(s.keys)),
	}
	for _, rec := range s.keys {
		out.Keys[rec.Alias] = *rec
		if rec.Status == "active" {
			out.ActiveKeys++
		}
	}
	return out
}

func bearer(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	issuer := fs.String("issuer", "", "OIDC issuer URL published in discovery")
	jwksFile := fs.String("jwks-file", "", "public JWKS JSON file")
	tlsCert := fs.String("tls-cert", "", "OIDC TLS certificate file")
	tlsKey := fs.String("tls-key", "", "OIDC TLS private key file")
	mgmtAddr := fs.String("mgmt-addr", ":4000", "LiteLLM management API listen address")
	gatewayAddr := fs.String("gateway-addr", ":8080", "OpenAI-compatible gateway listen address")
	otlpAddr := fs.String("otlp-addr", ":4318", "OTLP HTTP listen address")
	oidcAddr := fs.String("oidc-addr", ":8443", "OIDC TLS listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	masterKey := os.Getenv("FIXTURE_MASTER_KEY")
	if masterKey == "" {
		return errors.New("FIXTURE_MASTER_KEY is required")
	}
	if *issuer == "" || *jwksFile == "" || *tlsCert == "" || *tlsKey == "" {
		return errors.New("--issuer, --jwks-file, --tls-cert, and --tls-key are required")
	}
	jwksBytes, err := os.ReadFile(*jwksFile)
	if err != nil {
		return err
	}
	cert, err := tls.LoadX509KeyPair(*tlsCert, *tlsKey)
	if err != nil {
		return err
	}
	state := &fixtureState{keys: make(map[string]*keyRecord)}

	// Management API: LiteLLM-compatible subset.
	mgmtMux := http.NewServeMux()
	mgmtMux.HandleFunc("/health/readiness", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"status": "ok"})
	})
	mgmtMux.HandleFunc("/key/generate", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"error": "method not allowed"})
			return
		}
		if bearer(r) != masterKey {
			writeJSON(w, 401, map[string]any{"error": "unauthorized"})
			return
		}
		var body struct {
			KeyAlias  string  `json:"key_alias"`
			MaxBudget float64 `json:"max_budget"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]any{"error": "bad request"})
			return
		}
		raw := make([]byte, 16)
		if _, err := rand.Read(raw); err != nil {
			writeJSON(w, 500, map[string]any{"error": "generation failed"})
			return
		}
		key := "sk-fixture-" + hex.EncodeToString(raw)
		alias := body.KeyAlias
		if alias == "" {
			alias = "unaliased"
		}
		state.mu.Lock()
		state.keys[key] = &keyRecord{Alias: alias, Status: "active", MaxBudget: body.MaxBudget}
		state.generated++
		state.mu.Unlock()
		log.Printf("key_generated alias=%s", alias)
		writeJSON(w, 200, map[string]any{"key": key, "key_alias": alias, "expires": nil})
	})
	mgmtMux.HandleFunc("/key/info", func(w http.ResponseWriter, r *http.Request) {
		if bearer(r) != masterKey {
			writeJSON(w, 401, map[string]any{"error": "unauthorized"})
			return
		}
		key := r.URL.Query().Get("key")
		state.mu.Lock()
		rec, ok := state.keys[key]
		var copyRec keyRecord
		if ok {
			copyRec = *rec
		}
		state.mu.Unlock()
		if !ok {
			writeJSON(w, 404, map[string]any{"error": "key not found"})
			return
		}
		writeJSON(w, 200, map[string]any{
			"key_alias":  copyRec.Alias,
			"status":     copyRec.Status,
			"spend":      0,
			"max_budget": copyRec.MaxBudget,
			"expires":    nil,
		})
	})
	mgmtMux.HandleFunc("/key/delete", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"error": "method not allowed"})
			return
		}
		if bearer(r) != masterKey {
			writeJSON(w, 401, map[string]any{"error": "unauthorized"})
			return
		}
		var body struct {
			Keys []string `json:"keys"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]any{"error": "bad request"})
			return
		}
		deleted := make([]string, 0, len(body.Keys))
		state.mu.Lock()
		for _, key := range body.Keys {
			if rec, ok := state.keys[key]; ok {
				rec.Status = "deleted"
				state.deleted++
			}
			deleted = append(deleted, key)
		}
		state.mu.Unlock()
		log.Printf("keys_deleted count=%d", len(deleted))
		writeJSON(w, 200, map[string]any{"deleted_keys": deleted})
	})
	mgmtMux.HandleFunc("/spend/logs", func(w http.ResponseWriter, r *http.Request) {
		if bearer(r) != masterKey {
			writeJSON(w, 401, map[string]any{"error": "unauthorized"})
			return
		}
		writeJSON(w, 200, []any{})
	})
	mgmtMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 404, map[string]any{"error": "not found"})
	})

	// Gateway: OpenAI-compatible chat completions plus fixture stats.
	gatewayMux := http.NewServeMux()
	gatewayMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"status": "ok"})
	})
	checkKey := func(w http.ResponseWriter, r *http.Request) (keyRecord, bool) {
		key := bearer(r)
		state.mu.Lock()
		defer state.mu.Unlock()
		if key == "" {
			state.chatInvalid++
			writeJSON(w, 401, map[string]any{"error": "missing key"})
			return keyRecord{}, false
		}
		rec, ok := state.keys[key]
		if !ok {
			state.chatInvalid++
			writeJSON(w, 401, map[string]any{"error": "invalid key"})
			return keyRecord{}, false
		}
		if rec.Status != "active" {
			state.chatRevoked++
			writeJSON(w, 401, map[string]any{"error": "key revoked"})
			return keyRecord{}, false
		}
		return *rec, true
	}
	serveChat := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"error": "method not allowed"})
			return
		}
		rec, ok := checkKey(w, r)
		if !ok {
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
		model := body.Model
		if model == "" {
			model = "deepseek-flash"
		}
		state.mu.Lock()
		state.chatOK++
		state.requestedModel = model
		state.mu.Unlock()
		log.Printf("chat_completion alias=%s model=%s", rec.Alias, model)
		writeJSON(w, 200, map[string]any{
			"id":      "chatcmpl-fixture",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []any{map[string]any{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "agentarch-run-ok"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
		})
	}
	gatewayMux.HandleFunc("/v1/chat/completions", serveChat)
	gatewayMux.HandleFunc("/chat/completions", serveChat)
	gatewayMux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := checkKey(w, r); !ok {
			return
		}
		writeJSON(w, 200, map[string]any{"object": "list", "data": []any{
			map[string]any{"id": "deepseek-flash", "object": "model"},
			map[string]any{"id": "deepseek-chat", "object": "model"},
		}})
	})
	gatewayMux.HandleFunc("/admin/stats", func(w http.ResponseWriter, r *http.Request) {
		state.mu.Lock()
		state.adminRequests++
		state.mu.Unlock()
		writeJSON(w, 200, state.stats())
	})

	// OTLP/HTTP receiver: counts requests and bytes; spans are not parsed.
	otlpMux := http.NewServeMux()
	otlpMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"status": "ok"})
	})
	receive := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"error": "method not allowed"})
			return
		}
		var reader io.Reader = io.LimitReader(r.Body, 8<<20)
		if strings.Contains(strings.ToLower(r.Header.Get("Content-Encoding")), "gzip") {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				writeJSON(w, 400, map[string]any{"error": "bad gzip"})
				return
			}
			defer gz.Close()
			reader = io.LimitReader(gz, 8<<20)
		}
		body, _ := io.ReadAll(reader)
		state.mu.Lock()
		state.otlpRequests++
		state.otlpBytes += int64(len(body))
		state.mu.Unlock()
		log.Printf("otlp path=%s bytes=%d", r.URL.Path, len(body))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("{}"))
	}
	otlpMux.HandleFunc("/v1/traces", receive)
	otlpMux.HandleFunc("/v1/metrics", receive)
	otlpMux.HandleFunc("/v1/logs", receive)

	// OIDC issuer over TLS.
	oidcMux := http.NewServeMux()
	oidcMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"status": "ok"})
	})
	oidcMux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		state.mu.Lock()
		state.oidcDiscovery++
		state.mu.Unlock()
		log.Printf("oidc_discovery")
		base := strings.TrimRight(*issuer, "/")
		writeJSON(w, 200, map[string]any{
			"issuer":                                base,
			"jwks_uri":                              base + "/jwks",
			"token_endpoint":                        base + "/token",
			"response_types_supported":              []string{"id_token"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"ES256"},
		})
	})
	oidcMux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		state.mu.Lock()
		state.oidcJWKS++
		state.mu.Unlock()
		log.Printf("oidc_jwks")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write(jwksBytes)
	})

	type runningServer struct {
		name string
		srv  *http.Server
	}
	servers := []runningServer{
		{name: "mgmt", srv: &http.Server{Addr: *mgmtAddr, Handler: mgmtMux, ReadHeaderTimeout: 5 * time.Second}},
		{name: "gateway", srv: &http.Server{Addr: *gatewayAddr, Handler: gatewayMux, ReadHeaderTimeout: 5 * time.Second}},
		{name: "otlp", srv: &http.Server{Addr: *otlpAddr, Handler: otlpMux, ReadHeaderTimeout: 5 * time.Second}},
		{name: "oidc", srv: &http.Server{
			Addr:              *oidcAddr,
			Handler:           oidcMux,
			ReadHeaderTimeout: 5 * time.Second,
			TLSConfig: &tls.Config{
				MinVersion:   tls.VersionTLS12,
				Certificates: []tls.Certificate{cert},
			},
		}},
	}
	errCh := make(chan error, len(servers))
	for _, entry := range servers {
		entry := entry
		go func() {
			var err error
			if entry.name == "oidc" {
				err = entry.srv.ListenAndServeTLS("", "")
			} else {
				err = entry.srv.ListenAndServe()
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("%s: %w", entry.name, err)
			}
		}()
	}
	log.Printf("fixture listening: issuer=%s", *issuer)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errCh:
		return err
	case <-sigCh:
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, entry := range servers {
		_ = entry.srv.Shutdown(ctx)
	}
	return nil
}
