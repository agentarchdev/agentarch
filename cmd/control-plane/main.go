// Command control-plane serves the AgentArch run API.
//
// The run routes in api/openapi/control-plane.yaml are registered here. Phase
// 2 wires them over the litellm and sandbox stubs; later phases replace each
// stub behind the same interface.
package main

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"go.temporal.io/sdk/client"
	"k8s.io/client-go/dynamic"
	kubeclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/agentarchdev/agentarch/internal/auth"
	"github.com/agentarchdev/agentarch/internal/board"
	boardgithub "github.com/agentarchdev/agentarch/internal/board/github"
	"github.com/agentarchdev/agentarch/internal/board/githubapp"
	"github.com/agentarchdev/agentarch/internal/boardconfig"
	"github.com/agentarchdev/agentarch/internal/boardoutbox"
	"github.com/agentarchdev/agentarch/internal/boardpuller"
	"github.com/agentarchdev/agentarch/internal/boardroute"
	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/cardreconciler"
	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/checkstatus"
	"github.com/agentarchdev/agentarch/internal/claims"
	"github.com/agentarchdev/agentarch/internal/config"
	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/delivery"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/factoryreport"
	"github.com/agentarchdev/agentarch/internal/gitcred"
	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/lessonapp"
	"github.com/agentarchdev/agentarch/internal/lessonpublish"
	"github.com/agentarchdev/agentarch/internal/lessonturn"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/metrics"
	"github.com/agentarchdev/agentarch/internal/postgres"
	"github.com/agentarchdev/agentarch/internal/prcomment"
	"github.com/agentarchdev/agentarch/internal/prconflict"
	"github.com/agentarchdev/agentarch/internal/prread"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runcreate"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/runtimebuild"
	"github.com/agentarchdev/agentarch/internal/sandbox"
	"github.com/agentarchdev/agentarch/internal/sandbox/k8s"
	"github.com/agentarchdev/agentarch/internal/specialist"
	"github.com/agentarchdev/agentarch/internal/specialistreconcile"
	"github.com/agentarchdev/agentarch/internal/specialistschedule"
	"github.com/agentarchdev/agentarch/internal/specialistworkflow"
	runworkflow "github.com/agentarchdev/agentarch/internal/workflow"
)

var version = "dev"

// buildKeyClient returns the real LiteLLM client when LITELLM_URL is set and
// the hermetic stub otherwise.
func buildKeyClient(logger *slog.Logger) (litellm.Client, error) {
	baseURL, err := config.LiteLLMURL()
	if err != nil {
		return nil, err
	}
	if baseURL == "" {
		logger.Info("LITELLM_URL is unset: using the key client stub")
		return litellm.Stub{}, nil
	}
	masterKey, err := config.LiteLLMMasterKey()
	if err != nil {
		return nil, err
	}
	if masterKey == "" {
		return nil, errors.New("LITELLM_URL is set but LITELLM_MASTER_KEY is empty")
	}
	client, err := litellm.NewHTTPClient(baseURL, masterKey)
	if err != nil {
		return nil, err
	}
	logger.Info("using the LiteLLM key client", "url", baseURL)
	return client, nil
}

// buildRuntime selects the runtime adapter. The sandbox adapter reads the
// SandboxTemplate through a dynamic client, which works in-cluster and from a
// developer's kubeconfig.
func buildRuntime(logger *slog.Logger) (sandbox.AgentRun, error) {
	rawMode, err := config.RuntimeMode()
	if err != nil {
		return nil, err
	}
	mode, err := sandbox.Parse(rawMode)
	if err != nil {
		return nil, err
	}
	if mode != sandbox.Sandbox {
		return nil, fmt.Errorf("runtime.mode %q is not implemented in this slice", mode)
	}

	namespace, err := config.SandboxNamespace()
	if err != nil {
		return nil, err
	}
	templateName, err := config.SandboxTemplateName()
	if err != nil {
		return nil, err
	}
	// The pod's gateway is not always the control plane's: a control plane
	// running outside the cluster calls a forwarded address while its pods call
	// the service name. RUN_GATEWAY_URL names the pod's.
	gatewayURL, err := config.RunGatewayURL()
	if err != nil {
		return nil, err
	}
	otlpEndpoint, err := config.AgentOTLPEndpoint()
	if err != nil {
		return nil, err
	}
	egressProxyURL, err := config.EgressProxyURL()
	if err != nil {
		return nil, err
	}
	initImage, err := config.SandboxInitImage()
	if err != nil {
		return nil, err
	}
	kubeConfig, err := kubeConfig()
	if err != nil {
		return nil, err
	}
	client, err := dynamic.NewForConfig(kubeConfig)
	if err != nil {
		return nil, fmt.Errorf("build Kubernetes client: %w", err)
	}
	adapter, err := k8s.New(k8s.Config{
		Client:         client,
		Namespace:      namespace,
		TemplateName:   templateName,
		GatewayURL:     gatewayURL,
		OTLPEndpoint:   otlpEndpoint,
		EgressProxyURL: egressProxyURL,
		EgressNoProxy:  config.EgressNoProxy(),
		InitImage:      initImage,
	})
	if err != nil {
		return nil, err
	}
	logger.Info("using the agent-sandbox runtime adapter",
		"namespace", namespace, "template", templateName,
		"egress_proxy", egressProxyURL != "", "init_image", initImage)
	return adapter, nil
}

// kubeConfig prefers in-cluster credentials and falls back to the standard
// kubeconfig lookup, so the binary runs both ways.
func kubeConfig() (*rest.Config, error) {
	if cfg, err := rest.InClusterConfig(); err == nil {
		return cfg, nil
	}
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		loadingRules, &clientcmd.ConfigOverrides{},
	).ClientConfig()
}

// buildKubeClient returns the typed client the factory reader and sync use.
func buildKubeClient() (kubeclient.Interface, error) {
	config, err := kubeConfig()
	if err != nil {
		return nil, err
	}
	client, err := kubeclient.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("build Kubernetes client: %w", err)
	}
	return client, nil
}

// buildHandoff returns the board handoff runner, or nil when the deployment
// has no board. It fails closed on an unsupported provider: a stack that names
// one should not silently land no cards.
func buildHandoff(logger *slog.Logger, namespace string, queue boardoutbox.Queue) (*handoff.Service, error) {
	provider, err := config.BoardProvider()
	if err != nil {
		return nil, err
	}
	if provider == "" {
		return nil, nil
	}
	if provider != handoff.ProviderGitHub {
		return nil, fmt.Errorf("BOARD_PROVIDER %q is not supported: want %q", provider, handoff.ProviderGitHub)
	}
	apiURL, err := config.BoardAPIURL()
	if err != nil {
		return nil, err
	}
	if apiURL == "" {
		apiURL = "https://api.github.com"
	}
	grafanaURL, err := config.GrafanaURL()
	if err != nil {
		return nil, err
	}
	restConfig, err := kubeConfig()
	if err != nil {
		return nil, err
	}
	typed, err := kubeclient.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("build Kubernetes client for board config: %w", err)
	}

	graphqlURL := apiURL + "/graphql"
	boardSecrets := boardconfig.K8s{Client: typed, Namespace: namespace}
	runner := &handoff.Service{
		Configs:    boardSecrets,
		Secrets:    boardSecrets,
		Tokens:     githubapp.New(apiURL, nil),
		Namespace:  namespace,
		Logs:       handoff.PodLogs{Client: typed, Namespace: namespace},
		GrafanaURL: grafanaURL,
		Logger:     logger,
		NewBoard: func(ws boardconfig.Workspace, token string) board.Board {
			adapter := boardgithub.New(boardgithub.Config{Endpoint: graphqlURL, Token: token}, nil)
			return boardoutbox.Wrap(queue, ws.Name, provider, adapter)
		},
		NewCardReader: func(token string) board.CardReader {
			return boardgithub.New(boardgithub.Config{Endpoint: graphqlURL, Token: token}, nil)
		},
	}
	logger.Info("board handoff enabled", "provider", provider, "api", apiURL, "namespace", namespace)
	return runner, nil
}

// buildCardBoards returns the resolver a card activity uses to reach one
// workspace's board, or nil when the deployment has no board. It mirrors
// buildHandoff: the same App credentials, the same endpoint, one adapter per
// call so a card's mirror never shares a token with another workspace's.
func buildCardBoards(logger *slog.Logger, namespace string) (cardworkflow.BoardFor, error) {
	provider, err := config.BoardProvider()
	if err != nil {
		return nil, err
	}
	if provider == "" {
		return nil, nil
	}
	if provider != handoff.ProviderGitHub {
		return nil, fmt.Errorf("BOARD_PROVIDER %q is not supported: want %q", provider, handoff.ProviderGitHub)
	}
	apiURL, err := config.BoardAPIURL()
	if err != nil {
		return nil, err
	}
	if apiURL == "" {
		apiURL = "https://api.github.com"
	}
	restConfig, err := kubeConfig()
	if err != nil {
		return nil, err
	}
	typed, err := kubeclient.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("build Kubernetes client for card boards: %w", err)
	}

	graphqlURL := apiURL + "/graphql"
	secrets := boardconfig.K8s{Client: typed, Namespace: namespace}
	tokens := githubapp.New(apiURL, nil)
	return func(ctx context.Context, workspace string) (board.Board, error) {
		credentials, err := secrets.Credentials(ctx, workspace)
		if err != nil {
			return nil, err
		}
		token, err := tokens.Token(ctx, githubapp.Credentials{
			AppID:          credentials.AppID,
			InstallationID: credentials.InstallationID,
			PrivateKey:     credentials.PrivateKey,
			Token:          credentials.Token,
		})
		if err != nil {
			return nil, fmt.Errorf("credential for workspace %q: %w", workspace, err)
		}
		return boardgithub.New(boardgithub.Config{Endpoint: graphqlURL, Token: token}, nil), nil
	}, nil
}

// cardRunner adapts the handoff service's card read to the workflow's
// serializable request and result.
type cardRunner struct{ service *handoff.Service }

func (c cardRunner) Read(ctx context.Context, req runworkflow.CardRequest) (runworkflow.Card, error) {
	card, err := c.service.ReadCard(ctx, handoff.CardRequest{
		WorkspaceID: req.WorkspaceID,
		Provider:    req.Provider,
		Board:       req.Board,
		Item:        req.Item,
	})
	if err != nil {
		return runworkflow.Card{}, err
	}
	return runworkflow.Card{Title: card.Title, Body: card.Body, URL: card.URL}, nil
}

// prFeedbackReader adapts the read-only PR client to the card workflow's
// pull-request feedback activity.
type prFeedbackReader struct{ client *prread.Client }

func (r prFeedbackReader) PullRequestState(
	ctx context.Context, workspace, repository string, number int,
) (cardworkflow.PRState, error) {
	pr, err := r.client.PullRequest(ctx, workspace, repository, number)
	if err != nil {
		var apiErr *prread.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return cardworkflow.PRState{}, fmt.Errorf("%w: %v", cardworkflow.ErrPRNotFound, err)
		}
		return cardworkflow.PRState{}, err
	}
	return cardworkflow.PRState{
		State:    pr.State,
		Merged:   pr.Merged || pr.MergedAt != nil,
		HeadSHA:  pr.Head.SHA,
		HeadRef:  pr.Head.Ref,
		HeadRepo: pr.Head.Repo.FullName,
		BaseRepo: pr.Base.Repo.FullName,
		URL:      pr.HTMLURL,
	}, nil
}

// prConflictReader adapts the read-only PR client to the conflict detector.
type prConflictReader struct{ client *prread.Client }

func (r prConflictReader) PullRequestState(
	ctx context.Context, workspace, repository string, number int,
) (prconflict.PRState, error) {
	pr, err := r.client.PullRequest(ctx, workspace, repository, number)
	if err != nil {
		var apiErr *prread.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return prconflict.PRState{}, fmt.Errorf("%w: %v", cardworkflow.ErrPRNotFound, err)
		}
		return prconflict.PRState{}, err
	}
	return prconflict.PRState{
		State:          pr.State,
		Merged:         pr.Merged || pr.MergedAt != nil,
		HeadSHA:        pr.Head.SHA,
		HeadRef:        pr.Head.Ref,
		HeadRepo:       pr.Head.Repo.FullName,
		BaseRepo:       pr.Base.Repo.FullName,
		URL:            pr.HTMLURL,
		Mergeable:      pr.Mergeable,
		MergeableState: pr.MergeableState,
	}, nil
}

// LatestHumanFeedback returns the most recent non-empty human review or
// comment on the linked pull request, redacted and bounded. Platform bot
// comments and the configured board logins are excluded.
func (r prFeedbackReader) LatestHumanFeedback(
	ctx context.Context, workspace, repository string, number int, excluded []string,
) (string, error) {
	type candidate struct {
		at   time.Time
		id   int64
		body string
	}
	var best candidate
	consider := func(at time.Time, id int64, body string) {
		body = strings.TrimSpace(credscan.Redact(body))
		if body == "" {
			return
		}
		if best.body == "" || at.After(best.at) || (at.Equal(best.at) && id > best.id) {
			best = candidate{at: at, id: id, body: body}
		}
	}
	isHuman := func(user prread.User) bool {
		login := strings.TrimSpace(user.Login)
		if login == "" || !strings.EqualFold(strings.TrimSpace(user.Type), "User") {
			return false
		}
		lower := strings.ToLower(login)
		if strings.HasSuffix(lower, "[bot]") || strings.HasSuffix(lower, "-bot") {
			return false
		}
		for _, name := range excluded {
			if strings.EqualFold(strings.TrimSpace(name), login) {
				return false
			}
		}
		return true
	}
	parseTime := func(raw string, fallback int64) time.Time {
		if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(raw)); err == nil {
			return parsed.UTC()
		}
		return time.Unix(fallback, 0).UTC()
	}
	reviews, err := r.client.Reviews(ctx, workspace, repository, number)
	if err != nil {
		return "", err
	}
	for _, review := range reviews {
		if !isHuman(review.User) {
			continue
		}
		consider(parseTime(review.SubmittedAt, review.ID), review.ID, review.Body)
	}
	reviewComments, err := r.client.PullRequestReviewComments(ctx, workspace, repository, number)
	if err != nil {
		return "", err
	}
	for _, comment := range reviewComments {
		if !isHuman(comment.User) {
			continue
		}
		consider(parseTime(comment.CreatedAt, comment.ID), comment.ID, comment.Body)
	}
	issueComments, err := r.client.IssueComments(ctx, workspace, repository, number)
	if err != nil {
		return "", err
	}
	for _, comment := range issueComments {
		if !isHuman(comment.User) {
			continue
		}
		consider(parseTime(firstNonEmptyString(comment.CreatedAt, comment.UpdatedAt), comment.ID), comment.ID, comment.Body)
	}
	text := best.body
	if len([]rune(text)) > 4000 {
		text = strings.TrimSpace(string([]rune(text)[:3997])) + "..."
	}
	return text, nil
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// prHeadLookup adapts the read-only PR client to the card workflow's fallback
// for check_run payloads whose pull_requests arrays are both empty.
type prHeadLookup struct{ client *prread.Client }

func (l prHeadLookup) PullRequestByHead(
	ctx context.Context, workspace, repository, branch, headSHA string,
) (cardworkflow.PRHead, bool, error) {
	pr, found, err := l.client.PullRequestByHead(ctx, workspace, repository, branch, headSHA)
	if err != nil || !found {
		return cardworkflow.PRHead{}, false, err
	}
	return cardworkflow.PRHead{
		Number:   pr.Number,
		URL:      pr.HTMLURL,
		State:    pr.State,
		HeadRef:  pr.Head.Ref,
		HeadSHA:  pr.Head.SHA,
		HeadRepo: pr.Head.Repo.FullName,
		BaseRepo: pr.Base.Repo.FullName,
	}, true, nil
}

// prFeedbackComments adapts the bounded PR comment writer.
type prFeedbackComments struct{ client *prcomment.Client }

func (c prFeedbackComments) Comment(
	ctx context.Context, workspace, repository string, number int, body, marker string,
) error {
	return c.client.Comment(ctx, workspace, repository, number, body, marker)
}

// prFeedbackStops posts the marked comments for a follow-up run that stopped
// without changes, on the card and on the linked pull request.
type prFeedbackStops struct {
	boards cardworkflow.BoardFor
	pr     *prcomment.Client
}

func (s prFeedbackStops) CommentCard(
	ctx context.Context, workspace, project, item, body, marker string,
) error {
	if s.boards == nil {
		return errors.New("pr feedback stop comments: board adapter is not configured")
	}
	adapter, err := s.boards(ctx, workspace)
	if err != nil {
		return err
	}
	return adapter.Comment(ctx, board.ItemRef{Board: project, Item: item}, body, marker)
}

func (s prFeedbackStops) CommentPR(
	ctx context.Context, workspace, repository string, number int, body, marker string,
) error {
	if s.pr == nil {
		return errors.New("pr feedback stop comments: pull request commenter is not configured")
	}
	return s.pr.Comment(ctx, workspace, repository, number, body, marker)
}

// buildGitTokens returns the coding runs' repository credential minter. It is
// independent of the board App: the coding App writes one repository, while
// the board App reads project items.
func buildGitTokens(logger *slog.Logger, namespace string, repositories map[string][]string) (runworkflow.GitTokens, error) {
	if len(repositories) == 0 {
		// A deployment with no coding workspace needs no credential. The
		// minter is still returned so a coding create fails with the
		// repository message, not a nil dereference.
		logger.Info("no coding repositories configured; coding runs are refused at create")
	}
	apiURL, err := config.BoardAPIURL()
	if err != nil {
		return nil, err
	}
	if apiURL == "" {
		apiURL = "https://api.github.com"
	}
	typed, err := buildKubeClient()
	if err != nil {
		return nil, err
	}
	return &gitcred.Minter{
		Credentials:  gitcred.K8s{Client: typed, Namespace: namespace},
		Tokens:       githubapp.New(apiURL, nil),
		Repositories: repositories,
	}, nil
}

// buildClaimsSigner loads the ES256 key from AGENTARCH_CLAIMS_PRIVATE_KEY or its
// file, and generates an ephemeral key in development when neither is set.
func buildClaimsSigner(logger *slog.Logger, environment string) (*claims.ES256, error) {
	rawKey, err := config.ClaimsPrivateKey()
	if err != nil {
		return nil, err
	}
	keyFile, err := config.ClaimsPrivateKeyFile()
	if err != nil {
		return nil, err
	}
	if rawKey != "" && keyFile != "" {
		return nil, errors.New("set only one of AGENTARCH_CLAIMS_PRIVATE_KEY and AGENTARCH_CLAIMS_PRIVATE_KEY_FILE")
	}

	var pemBytes []byte
	switch {
	case rawKey != "":
		pemBytes = []byte(rawKey)
	case keyFile != "":
		pemBytes, err = os.ReadFile(keyFile)
		if err != nil {
			// The path is configuration, not the credential itself.
			return nil, fmt.Errorf("read AGENTARCH_CLAIMS_PRIVATE_KEY_FILE %q: %w", keyFile, err)
		}
	}

	var key *ecdsa.PrivateKey
	if len(pemBytes) == 0 {
		if environment == config.EnvProduction {
			return nil, errors.New("AGENTARCH_CLAIMS_PRIVATE_KEY is required when AGENTARCH_ENV=production")
		}
		generated, err := claims.GenerateKey()
		if err != nil {
			return nil, err
		}
		key = generated
		logger.Warn("AGENTARCH_CLAIMS_PRIVATE_KEY is unset: using an ephemeral signing key")
	} else {
		parsed, err := claims.ParsePEM(pemBytes)
		if err != nil {
			return nil, err
		}
		key = parsed
	}

	issuer, err := config.ClaimsIssuer()
	if err != nil {
		return nil, err
	}
	audience, err := config.ClaimsAudience()
	if err != nil {
		return nil, err
	}
	return claims.NewES256(key, issuer, audience)
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("control-plane stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	port, err := config.Port(8080)
	if err != nil {
		return err
	}
	metricsAddr, err := config.MetricsAddr()
	if err != nil {
		return err
	}
	metricsEnabled := metricsAddr != ""
	// The collector set exists even when the endpoint is off: activity and
	// workflow code record into it unconditionally.
	metricSet := metrics.New()

	// The durable claim and ledger stores are required. A control plane with no
	// database cannot fence a card or record a decision, so startup fails fast
	// instead of serving a partial platform.
	databaseURL, err := config.DatabaseURL()
	if err != nil {
		return err
	}
	if databaseURL == "" {
		return errors.New("DATABASE_URL is required: the card claim and decision ledger live in Postgres")
	}
	dbPool, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		return fmt.Errorf("open control-plane database: %w", err)
	}
	defer dbPool.Close()
	decisions := ledger.New(dbPool)
	claimStore := cardclaim.New(dbPool, decisions)
	checkStatuses := checkstatus.NewPostgresStore(dbPool)
	specialistStore := specialist.NewPostgresStore(dbPool)
	factoryReports := factoryreport.NewService(factoryreport.NewPostgresSource(dbPool))

	environment, err := config.Environment(config.EnvDevelopment)
	if err != nil {
		return err
	}
	authConfig, err := config.LoadAuthConfig(environment)
	if err != nil {
		return err
	}
	internalToken, err := config.InternalServiceToken()
	if err != nil {
		return err
	}
	var userAuth auth.Verifier
	switch authConfig.Mode {
	case config.AuthModeOIDC:
		userAuth, err = auth.NewOIDC(auth.OIDCConfig{
			Issuer:       authConfig.OIDC.Issuer,
			Audience:     authConfig.OIDC.Audience,
			JWKSURL:      authConfig.OIDC.JWKSURL,
			RolesClaims:  authConfig.OIDC.RolesClaims,
			RequireHTTPS: environment == config.EnvProduction,
		})
		if err != nil {
			return err
		}
	default:
		devToken, devErr := config.DevAuthToken()
		if devErr != nil {
			return devErr
		}
		userAuth, err = auth.NewDev(devToken, environment)
		if err != nil {
			return err
		}
	}

	keyTTL, err := config.RunKeyTTL()
	if err != nil {
		return err
	}
	startupTimeout, err := config.RunStartupTimeout()
	if err != nil {
		return err
	}
	keys, err := buildKeyClient(logger)
	if err != nil {
		return err
	}
	runtime, err := buildRuntime(logger)
	if err != nil {
		return err
	}
	signer, err := buildClaimsSigner(logger, environment)
	if err != nil {
		return err
	}
	namespace, err := config.SandboxNamespace()
	if err != nil {
		return err
	}
	// Run creation reads the workspace's current factory snapshot, and the
	// optional sync loop writes new ones. Both use the same typed client.
	factoryClient, err := buildKubeClient()
	if err != nil {
		return err
	}
	factoryReader := factory.Reader{Client: factoryClient, Namespace: namespace}
	temporalHostPort, err := config.TemporalHostPort()
	if err != nil {
		return err
	}
	temporalNamespace, err := config.TemporalNamespace()
	if err != nil {
		return err
	}
	taskQueue, err := config.TemporalTaskQueue()
	if err != nil {
		return err
	}
	temporalTLS, err := config.TemporalTLSFromEnv()
	if err != nil {
		return err
	}
	runWorker, err := config.WorkflowWorker()
	if err != nil {
		return err
	}
	factorySource, err := config.FactorySourceDir()
	if err != nil {
		return err
	}
	factorySyncInterval, err := config.FactorySyncInterval()
	if err != nil {
		return err
	}
	factoryWorkspaces, err := config.FactoryWorkspaces()
	if err != nil {
		return err
	}
	factoryReports.Lessons = factoryreport.FactoryLessonSource{
		Provider:   factoryReader,
		Workspaces: factoryWorkspaces,
	}
	factoryRegistries, err := config.AllowedImageRegistries()
	if err != nil {
		return err
	}
	factoryMCPHosts, err := config.MCPAllowedHosts()
	if err != nil {
		return err
	}
	factoryHarnessBase, err := config.RuntimeHarnessBase()
	if err != nil {
		return err
	}
	factoryPolicyTimeout, err := config.PolicyMaxTimeoutSeconds()
	if err != nil {
		return err
	}
	factoryPolicyBudget, err := config.PolicyMaxBudgetUSD()
	if err != nil {
		return err
	}
	repositories, err := config.GitRepositories()
	if err != nil {
		return err
	}
	outboxEnabled, err := config.BoardOutboxEnabled()
	if err != nil {
		return err
	}
	pullerEnabled, err := config.BoardPullerEnabled()
	if err != nil {
		return err
	}
	pullerInterval, err := config.BoardPullerInterval()
	if err != nil {
		return err
	}
	outboxRate, err := config.BoardOutboxRatePerSecond()
	if err != nil {
		return err
	}
	runtimeBuilderConfig, err := config.RuntimeBuilder()
	if err != nil {
		return err
	}

	temporalOptions, err := temporalTLS.ClientOptions(temporalHostPort, temporalNamespace)
	if err != nil {
		return fmt.Errorf("configure Temporal client: %w", err)
	}
	// The worker emits the run workflow's per-run counters through this
	// handler; the SDK suppresses them during replay.
	temporalOptions.MetricsHandler = runworkflow.NewMetricsHandler(metricSet)
	temporalClient, err := client.NewLazyClient(temporalOptions)
	if err != nil {
		return fmt.Errorf("create Temporal client: %w", err)
	}
	defer temporalClient.Close()

	// The durable run store is shared by every API replica and by Temporal
	// workers (including a separately scaled WORKFLOW_WORKER process), so a
	// restart keeps the key record and idempotency outcome, and cross-replica
	// creates serialize on database leases.
	store := runs.NewPostgresStoreWithOptions(dbPool, runs.PostgresStoreOptions{
		OnLeaseError: func(lockKey string, err error) {
			logger.Error("run store lease renewal failed", "lock_key", lockKey, "error", err)
		},
	})
	// The store holds the record written at create. It answers a GET whose
	// workflow query is not ready yet, so a read immediately after POST sees
	// the pending run instead of a 500.
	projection := runs.NewTemporalProjection(temporalClient)
	projection.Fallback = store
	projection.Metrics = metricSet

	runMeta := runmeta.K8s{Client: factoryClient, Namespace: namespace}
	rejections := rejection.K8s{Client: factoryClient, Namespace: namespace}

	// One run-creation service serves both callers: the public POST /v1/runs
	// handler and the card workflow's start-run activity. A card-started run
	// therefore passes the same policy and idempotency rules as an API call.
	creation := runcreate.New(runcreate.Deps{
		Store:                   store,
		Projection:              projection,
		Keys:                    keys,
		Workflow:                runworkflow.NewStarter(temporalClient, taskQueue, startupTimeout),
		Factory:                 factoryReader,
		Repositories:            repositories,
		SandboxNamespace:        namespace,
		KeyTTL:                  keyTTL,
		StartupTimeout:          startupTimeout,
		PolicyMaxTimeoutSeconds: factoryPolicyTimeout,
		PolicyMaxBudgetUSD:      factoryPolicyBudget,
		RunMeta:                 runMeta,
		Claims:                  claimStore,
		Decisions:               decisions,
		Metrics:                 metricSet,
		Logger:                  logger,
	})

	var outboxStore *boardoutbox.Postgres
	var outboxQueue boardoutbox.Queue
	if outboxEnabled {
		outboxStore = boardoutbox.NewPostgres(dbPool)
		outboxQueue = outboxStore
	}
	handoffRunner, err := buildHandoff(logger, namespace, outboxQueue)
	if err != nil {
		return err
	}
	if handoffRunner != nil {
		handoffRunner.Claims = claimStore
		handoffRunner.Decisions = decisions
		handoffRunner.Checks = checkStatuses
	}
	rawCardBoards, err := buildCardBoards(logger, namespace)
	if err != nil {
		return err
	}
	cardBoards := rawCardBoards
	if outboxQueue != nil && rawCardBoards != nil {
		cardBoards = func(ctx context.Context, workspace string) (board.Board, error) {
			raw, err := rawCardBoards(ctx, workspace)
			if err != nil {
				return nil, err
			}
			return boardoutbox.Wrap(outboxQueue, workspace, handoff.ProviderGitHub, raw), nil
		}
	}
	deliveries := delivery.K8s{Client: factoryClient, Namespace: namespace}
	// The leader turn calls the same gateway the run pods call, with a key it
	// mints per turn and revokes when the turn ends. It has no board credential
	// of its own: the turn's card read goes through the same adapter the mirror
	// uses.
	leaderGateway, err := config.GatewayURL()
	if err != nil {
		return err
	}
	tempoURL, err := config.TempoURL()
	if err != nil {
		return err
	}
	prometheusURL, err := config.PrometheusURL()
	if err != nil {
		return err
	}
	leaderModel, err := leaderturn.NewModel(leaderturn.ModelConfig{BaseURL: leaderGateway})
	if err != nil {
		return err
	}
	lessonAPIURLForComments, err := config.BoardAPIURL()
	if err != nil {
		return err
	}
	if lessonAPIURLForComments == "" {
		lessonAPIURLForComments = prread.DefaultBaseURL
	}
	prCommentClient := prcomment.NewWithEndpoint(lessonAPIURLForComments, prcomment.AppTokenSource{
		Credentials: gitcred.K8s{Client: factoryClient, Namespace: namespace},
		Tokens:      githubapp.New(lessonAPIURLForComments, nil),
	}, nil)
	cardActivities := &cardworkflow.Activities{
		Creator:       creation,
		Boards:        cardBoards,
		Deliveries:    deliveries,
		Claims:        claimStore,
		Decisions:     decisions,
		Rejections:    rejections,
		LessonStarter: runworkflow.NewLessonStarter(temporalClient, taskQueue),
		// Advisory specialist workflows start from pinned definitions and
		// publish stored results back to the card.
		SpecialistStarter: &specialistworkflow.Starter{Client: temporalClient, TaskQueue: taskQueue},
		Specialists:       specialistStore,
		// A child run's status comes from the same projection a person reads,
		// so the card settles a child on the status the API would show.
		Runs:    projection,
		RunMeta: runMeta,
		Turns: &leaderturn.Turn{
			Model:  leaderModel,
			Keys:   keys,
			Boards: leaderturn.BoardFor(cardBoards),
			Logger: logger,
		},
		Logger: logger,
	}
	boardLogins, err := config.GitHubBoardLogins()
	if err != nil {
		return err
	}
	if len(boardLogins) == 0 {
		logger.Info("no platform board logins excluded from pull reviewers: GITHUB_BOARD_LOGINS is unset")
	}
	cardActivities.BoardLogins = boardLogins
	lessonAPIURL, err := config.BoardAPIURL()
	if err != nil {
		return err
	}
	if lessonAPIURL == "" {
		lessonAPIURL = prread.DefaultBaseURL
	}
	// The lesson loop reads public GitHub metadata with the workspace's
	// existing coding App credentials narrowed to one repository read-only.
	lessonPRRead := prread.NewWithEndpoint(lessonAPIURL, prread.AppTokenSource{
		Credentials: gitcred.K8s{Client: factoryClient, Namespace: namespace},
		Tokens:      githubapp.New(lessonAPIURL, nil),
	}, nil)
	codeownersReader := &githubCodeownersReader{
		credentials: boardconfig.K8s{Client: factoryClient, Namespace: namespace},
		tokens:      githubapp.New(lessonAPIURL, nil),
		apiURL:      lessonAPIURL,
	}
	cardActivities.Codeowners = codeownersReader
	cardActivities.PRReader = prFeedbackReader{client: lessonPRRead}
	cardActivities.PRFeedback = prFeedbackReader{client: lessonPRRead}
	cardActivities.PRHeads = prHeadLookup{client: lessonPRRead}
	cardActivities.PRComments = prFeedbackComments{client: prCommentClient}
	cardActivities.PRDiff = lessonPRRead
	cardActivities.Checks = checkStatuses
	var lessonCards lessonturn.CardFor
	if cardBoards != nil {
		lessonCards = func(ctx context.Context, workspace string) (board.CardReader, error) {
			adapter, err := cardBoards(ctx, workspace)
			if err != nil {
				return nil, err
			}
			reader, ok := adapter.(board.CardReader)
			if !ok {
				return nil, nil
			}
			return reader, nil
		}
	}
	var lessonBoards lessonturn.BoardFor
	if cardBoards != nil {
		lessonBoards = lessonturn.BoardFor(cardBoards)
	}
	lessonGateway, err := config.LessonGatewayURL()
	if err != nil {
		return err
	}
	lessonModelName, err := config.LessonModel()
	if err != nil {
		return err
	}
	lessonTurnModel, err := lessonturn.NewModel(lessonturn.ModelConfig{
		BaseURL: lessonGateway,
		Name:    lessonModelName,
	})
	if err != nil {
		return err
	}
	// The publisher uses the separate agentarch-lessons App credential scoped
	// only to agentarch-config; the coding run credential never writes the
	// configuration repository.
	lessonAppTokens := lessonapp.TokenSource{
		Credentials: lessonapp.K8s{Client: factoryClient, Namespace: namespace},
		Tokens:      githubapp.New(lessonAPIURL, nil),
		Namespace:   namespace,
	}
	lessonPublisher := &lessonpublish.Publisher{
		Client:    lessonpublish.NewWithEndpoint(lessonAPIURL, lessonAppTokens, nil),
		Dismissed: lessonturn.DismissalChecker{Rejections: rejections}.Dismissed,
	}
	lessonActivities := &lessonturn.Activities{
		Rejections:            rejections,
		Outcomes:              rejections,
		RunMeta:               runMeta,
		Factory:               factoryReader,
		PRRead:                lessonPRRead,
		Boards:                lessonBoards,
		Cards:                 lessonCards,
		BoardLogins:           boardLogins,
		Publisher:             lessonPublisher,
		PublishOutcomes:       rejections,
		RetireOutcomes:        rejections,
		LessonWorkflowRunning: runworkflow.NewLessonStateReader(temporalClient).Running,
		Logger:                logger,
	}
	lessonTurn := &lessonturn.Turn{
		Model:  lessonTurnModel,
		Keys:   keys,
		Logger: logger,
	}
	gitTokens, err := buildGitTokens(logger, namespace, repositories)
	if err != nil {
		return err
	}
	var cards runworkflow.CardReader
	var runner runworkflow.HandoffRunner
	var logs handoff.Logs = handoff.PodLogs{Client: factoryClient, Namespace: namespace}
	if handoffRunner != nil {
		runner = handoffRunner
		cards = cardRunner{service: handoffRunner}
	}
	specialistActivities := &specialistworkflow.Activities{
		Creator:    creation,
		Runs:       projection,
		Store:      specialistStore,
		PRComments: prCommentClient,
		Cards:      &specialistworkflow.CardSignaler{Client: temporalClient},
		Decisions:  decisions,
	}
	activities := &runworkflow.Activities{
		Logger:        logger,
		Runtime:       runtime,
		Keys:          keys,
		Store:         store,
		Claims:        signer,
		CardClaims:    claimStore,
		Decisions:     decisions,
		Handoff:       runner,
		Cards:         cards,
		GitTokens:     gitTokens,
		Logs:          logs,
		Namespace:     namespace,
		SpendSettle:   time.Second,
		Metrics:       metricSet,
		PRStops:       prFeedbackStops{boards: cardBoards, pr: prCommentClient},
		Rejections:    rejections,
		LessonStarter: runworkflow.NewLessonStarter(temporalClient, taskQueue),
	}

	if runWorker {
		worker, err := runworkflow.NewWorker(runworkflow.WorkerConfig{
			Client:               temporalClient,
			TaskQueue:            taskQueue,
			Activities:           activities,
			CardActivities:       cardActivities,
			LessonActivities:     lessonActivities,
			LessonTurn:           lessonTurn,
			SpecialistActivities: specialistActivities,
		})
		if err != nil {
			return err
		}
		if err := worker.Start(); err != nil {
			return fmt.Errorf("start run workflow worker: %w", err)
		}
		metricSet.SetWorkerUp(true)
		defer func() {
			metricSet.SetWorkerUp(false)
			worker.Stop()
		}()
		logger.Info("run workflow worker started",
			"hostport", temporalHostPort, "namespace", temporalNamespace, "taskQueue", taskQueue,
			"tls", temporalTLS.Enabled, "mtls", temporalTLS.ClientCertificateConfigured(),
			"apiKey", temporalTLS.APIKeyConfigured())
	} else {
		logger.Info("run workflow worker disabled: WORKFLOW_WORKER is false; serving API only")
	}

	// The board route index is a read model over the same published snapshots
	// the API serves. It resolves an inbound delivery's project to the
	// workspace whose squad owns it. It is built at start and rebuilt on the
	// factory sync cadence below, so a republished workspace reaches the next
	// delivery without a restart.
	factoryProvider, err := config.BoardProvider()
	if err != nil {
		return err
	}
	boardRoutes, err := boardroute.Load(context.Background(), factoryProvider, factoryWorkspaces, factoryReader)
	if err != nil {
		return fmt.Errorf("load board route index: %w", err)
	}
	logger.Info("board route index loaded",
		"provider", factoryProvider,
		"workspaceCount", len(factoryWorkspaces),
		"workspaces", strings.Join(factoryWorkspaces, ","),
		"routes", boardRoutes.Len())
	hookSecret, err := config.GitHubWebhookSecret()
	if err != nil {
		return err
	}
	if hookSecret == "" {
		logger.Info("github webhook disabled: GITHUB_WEBHOOK_SECRET is unset")
	}
	pullHookSecret, err := config.GitHubPullWebhookSecret()
	if err != nil {
		return err
	}
	if pullHookSecret == "" {
		logger.Info("github pull webhook disabled: GITHUB_PULL_WEBHOOK_SECRET is unset")
	}
	signalSecret, err := config.IntakeSignalSecret()
	if err != nil {
		return err
	}
	if signalSecret == "" {
		logger.Info("signal intake disabled: INTAKE_SIGNAL_SECRET is unset")
	}
	var intakeCards httpapi.CardCreatorResolver
	if rawCardBoards != nil {
		intakeCards = func(ctx context.Context, workspace string) (board.CardCreator, error) {
			adapter, err := rawCardBoards(ctx, workspace)
			if err != nil {
				return nil, err
			}
			creator, ok := adapter.(board.CardCreator)
			if !ok {
				return nil, fmt.Errorf("workspace %q board adapter cannot create cards", workspace)
			}
			return creator, nil
		}
	}
	if hookSecret != "" && len(factoryWorkspaces) == 0 {
		logger.Warn("github webhook is configured but FACTORY_WORKSPACES is empty; board deliveries will be ignored as unrouted")
	}
	if hookSecret != "" && factoryProvider != "" && boardRoutes.Len() == 0 {
		logger.Warn("board route index has no routes; board deliveries will be ignored as unrouted")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if metricsEnabled {
		go refreshFactoryMetrics(ctx, logger, factoryReports, metricSet, factoryReportRefreshInterval)
		logger.Info("factory report metrics refresh enabled", "interval", factoryReportRefreshInterval.String())
	}

	if runWorker {
		go creation.RunQueueDispatcher(ctx, runcreate.DefaultQueueDispatchInterval)
		logger.Info("run queue dispatcher started", "interval", runcreate.DefaultQueueDispatchInterval.String())
		cardGateway := &cardreconciler.TemporalGateway{Client: temporalClient}
		reconciler := cardreconciler.New(cardreconciler.Config{
			Source:  store,
			Cards:   cardGateway,
			Metrics: metricSet,
			Logger:  logger,
		})
		go reconciler.Run(ctx)
		logger.Info("card reconciler started", "interval", reconciler.Interval().String())

		conflicts := prconflict.New(prconflict.Config{
			Source:   prconflict.NewPostgresSource(dbPool),
			Reader:   prConflictReader{client: lessonPRRead},
			Signaler: cardGateway,
			Logger:   logger,
		})
		go conflicts.Run(ctx)
		logger.Info("pr conflict detector started", "interval", conflicts.Interval().String())

		results := specialistreconcile.New(specialistreconcile.Config{
			Source:    specialistStore,
			Signaler:  &specialistworkflow.CardSignaler{Client: temporalClient},
			Decisions: decisions,
			Logger:    logger,
		})
		go results.Run(ctx)
		logger.Info("specialist result reconciler started", "interval", results.Interval().String())

		schedules := specialistschedule.New(specialistschedule.Config{
			Workspaces:   factoryWorkspaces,
			Factory:      factoryReader,
			Refs:         lessonPRRead,
			Starter:      &specialistworkflow.Starter{Client: temporalClient, TaskQueue: taskQueue},
			Repositories: repositories,
			Logger:       logger,
		})
		go schedules.Run(ctx)
		logger.Info("specialist scheduler started", "interval", schedules.Interval().String())

		if pullerEnabled && rawCardBoards != nil && boardRoutes.Len() > 0 {
			puller := boardpuller.New(boardpuller.Config{
				Routes:       boardRoutes,
				Boards:       boardpuller.BoardResolver(rawCardBoards),
				Claims:       claimStore,
				Starter:      &cardworkflow.Starter{Client: temporalClient, TaskQueue: taskQueue},
				Runs:         store,
				Repositories: repositories,
				Logger:       logger,
				Interval:     pullerInterval,
			})
			go puller.Run(ctx)
			logger.Info("backlog puller started", "interval", puller.Interval().String())
		} else if pullerEnabled {
			logger.Info("backlog puller enabled but not started: no board, routes, or worker")
		}
	}

	if outboxEnabled && runWorker && outboxStore != nil && rawCardBoards != nil {
		outboxWorker := boardoutbox.NewWorker(outboxStore, boardoutbox.Boards(rawCardBoards), boardoutbox.WorkerOptions{
			RatePerSecond: outboxRate,
			Logger:        logger,
		})
		go outboxWorker.Run(ctx)
		logger.Info("board outbox worker started", "rate_per_second", outboxRate)
	} else if outboxEnabled {
		logger.Info("board outbox worker disabled: WORKFLOW_WORKER is false or no board is configured")
	}

	// The platform-hosted runtime builder. The API process validates and
	// records requests; only the WORKFLOW_WORKER process dispatches, polls and
	// proposes pins. The builder App credential is read from its Secret on
	// demand and never enters the dispatched build.
	runtimeBuilderStore := runtimebuild.NewPostgresStore(dbPool)
	runtimeBuilderTokens := &runtimebuild.AppTokenSource{
		Credentials: runtimebuild.K8sCredentialProvider{
			Client: factoryClient, Namespace: namespace, SecretName: runtimeBuilderConfig.AppSecret,
		},
		Tokens:             githubapp.New(lessonAPIURL, nil),
		PlatformRepository: runtimeBuilderConfig.PlatformRepository,
		Label:              fmt.Sprintf("Secret %s/%s", namespace, runtimeBuilderConfig.AppSecret),
	}
	runtimeBuilderConfigClient := runtimebuild.NewConfigClient(lessonAPIURL, nil, runtimeBuilderTokens)
	runtimeBuilderActions := runtimebuild.NewActionsClient(lessonAPIURL, nil, runtimeBuilderTokens,
		runtimeBuilderConfig.PlatformRepository, runtimeBuilderConfig.WorkflowFile, runtimeBuilderConfig.WorkflowRef)
	runtimeBuilderActions.BuildTimeout = runtimeBuilderConfig.BuildTimeout
	runtimeBuilderProposer := &runtimebuild.PinProposer{GitHub: runtimeBuilderConfigClient}
	runtimeBuilderHost, _ := os.Hostname()
	if runtimeBuilderHost == "" {
		runtimeBuilderHost = "unknown"
	}
	runtimeBuilderSvc := runtimebuild.NewService(runtimeBuilderConfig, runtimeBuilderStore,
		runtimeBuilderConfigClient, runtimeBuilderActions, runtimeBuilderProposer,
		fmt.Sprintf("control-plane-%s-%d", runtimeBuilderHost, os.Getpid()))
	// Only the WORKFLOW_WORKER process dispatches builds, polls runs and
	// finalizes pin proposals.
	runtimeBuilderSvc.Worker = runWorker
	if runtimeBuilderConfig.EffectiveEnabled() {
		logger.Info("runtime builder configured",
			"provider", runtimeBuilderConfig.Provider,
			"platform_repository", runtimeBuilderConfig.PlatformRepository,
			"workflow_ref", runtimeBuilderConfig.WorkflowRef,
			"workflow_file", runtimeBuilderConfig.WorkflowFile,
			"registry", runtimeBuilderConfig.Registry,
			"image_prefix", runtimeBuilderConfig.ImagePrefix,
			"harness_base", runtimeBuilderConfig.HarnessBase,
			"concurrency", runtimeBuilderConfig.Concurrency,
			"worker", runWorker)
	}
	if runWorker && runtimeBuilderConfig.EffectiveEnabled() {
		go func() {
			ticker := time.NewTicker(runtimeBuilderConfig.PollInterval)
			defer ticker.Stop()
			run := func() {
				if err := runtimeBuilderSvc.RunOnce(ctx); err != nil {
					logger.Error("runtime builder worker tick failed", "error", err)
				}
				if _, failure := runtimeBuilderSvc.BaseUpdate(ctx, runtimebuild.BaseUpdateRequest{}); failure != nil {
					logger.Error("runtime builder base sweep failed", "error", failure)
				}
			}
			// Detect a configured base change at startup before the first tick.
			run()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					run()
				}
			}
		}()
		logger.Info("runtime builder worker started", "poll_interval", runtimeBuilderConfig.PollInterval.String())
	} else if runtimeBuilderConfig.EffectiveEnabled() {
		logger.Info("runtime builder worker disabled: WORKFLOW_WORKER is false; API validates and records builds only")
	}

	readinessChecks := []httpapi.ReadinessCheck{
		{Name: "postgres", Check: dbPool.Ping},
		{Name: "temporal", Check: func(ctx context.Context) error {
			_, err := temporalClient.CheckHealth(ctx, &client.CheckHealthRequest{})
			return err
		}},
	}
	mux := httpapi.New(httpapi.Deps{
		Store:                   store,
		Projection:              projection,
		Keys:                    keys,
		KeyTTL:                  keyTTL,
		StartupTimeout:          startupTimeout,
		PolicyMaxTimeoutSeconds: factoryPolicyTimeout,
		PolicyMaxBudgetUSD:      factoryPolicyBudget,
		Workflow:                runworkflow.NewStarter(temporalClient, taskQueue, startupTimeout),
		Create:                  creation,
		SandboxNamespace:        namespace,
		Factory:                 factoryReader,
		Repositories:            repositories,
		Workspaces:              factoryWorkspaces,
		Version:                 version,
		StatusChecks:            readinessChecks,
		StartedAt:               time.Now().UTC(),
		WriteAuth: httpapi.WriteAuth{
			Scopes: authConfig.WriteScopes,
			Roles:  authConfig.WriteRoles,
		},
		UserAuth:              userAuth,
		InternalAuth:          auth.NewInternal(internalToken),
		Logger:                logger,
		Metrics:               metricSet,
		HookSecret:            []byte(hookSecret),
		BoardRoutes:           boardRoutes,
		CardStarter:           &cardworkflow.Starter{Client: temporalClient, TaskQueue: taskQueue},
		Deliveries:            deliveries,
		PullHookSecret:        []byte(pullHookSecret),
		RunMeta:               runMeta,
		Rejections:            rejections,
		RejectionReads:        rejections,
		LessonWorkflowRunning: runworkflow.NewLessonStateReader(temporalClient).Running,
		RunLogs:               logs,
		TempoURL:              tempoURL,
		PrometheusURL:         prometheusURL,
		LessonStarter:         runworkflow.NewLessonStarter(temporalClient, taskQueue),
		BoardLogins:           boardLogins,
		Cards:                 httpapi.CardResolver(lessonCards),
		Boards:                httpapi.BoardResolver(rawCardBoards),
		Claims:                claimStore,
		IssueCards:            claimStore,
		Decisions:             decisions,
		RuntimeBuilds:         runtimeBuilderSvc,
		FactoryReports:        factoryReports,
		Specialists:           specialistStore,
		SpecialistPullStarter: &specialistworkflow.Starter{Client: temporalClient, TaskQueue: taskQueue},
		Checks:                checkStatuses,
		PRRead:                lessonPRRead,
		IntakeCards:           intakeCards,
		SignalSecret:          []byte(signalSecret),
	})

	// The public half of the claims key, for any workload that verifies a
	// run token. There is no authentication on a public key document.
	mux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(signer.JWKS()); err != nil {
			logger.Error("write JWKS", "error", err)
		}
	})

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"status":"ok"}`)
	})
	// Readiness probes the dependencies this process actually needs. A failed
	// check returns 503 and never exits the process; /healthz above stays a
	// local liveness check so dependency outages do not restart the pod.
	mux.HandleFunc("GET /readyz", httpapi.ReadinessHandler(httpapi.ReadinessConfig{
		Checks: readinessChecks,
	}))
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, "{\"service\":\"control-plane\",\"version\":%q}\n", version)
	})

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	// The metrics endpoint is a second listener on purpose: the public API
	// authenticates every route, and scraping must not need a bearer token.
	metricsSrv := &http.Server{
		Addr:              metricsAddr,
		Handler:           metricSet.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	// Both durable record families are kept for 90 days. Pruning is best
	// effort: a failed pass logs and leaves the records for the next hour.
	go pruneLessonRecords(ctx, logger, runMeta, rejections)

	// The board route index follows the published snapshots. The read at start
	// may find nothing, because the sync loop publishes after boot, so the
	// index is rebuilt on the same cadence. A failed refresh keeps the routes
	// that already worked.
	if factoryProvider != "" {
		refresh := factorySyncInterval
		if refresh < time.Second {
			refresh = time.Second
		}
		go func() {
			ticker := time.NewTicker(refresh)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := boardRoutes.Reload(ctx, factoryProvider, factoryWorkspaces, factoryReader); err != nil {
						logger.Error("board route refresh failed", "error", err)
						continue
					}
				}
			}
		}()
	}

	// A directory refreshed by a git-sync sidecar or a mounted volume feeds the
	// same loader and writer factoryctl uses. The loop is optional: an
	// installation that publishes snapshots with factoryctl leaves it off. A
	// failed pass logs one line and leaves every pointer where it was.
	if factorySource != "" {
		watcher := factory.Watcher{
			SourceDir:               factorySource,
			Workspaces:              factoryWorkspaces,
			AllowedRegistries:       factoryRegistries,
			MCPHosts:                factoryMCPHosts,
			HarnessBase:             factoryHarnessBase,
			PolicyMaxTimeoutSeconds: factoryPolicyTimeout,
			PolicyMaxBudgetUSD:      factoryPolicyBudget,
			Syncer:                  factory.Syncer{Client: factoryClient, Namespace: namespace},
			Interval:                factorySyncInterval,
			Logger:                  logger,
		}
		go watcher.Run(ctx)
		logger.Info("factory sync enabled",
			"source", factorySource,
			"interval", factorySyncInterval.String(),
			"allowList", len(factoryWorkspaces))
	}

	errCh := make(chan error, 2)
	go func() {
		logger.Info("control-plane listening", "addr", srv.Addr, "version", version)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	if metricsEnabled {
		go func() {
			logger.Info("metrics listening", "addr", metricsSrv.Addr)
			if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("metrics endpoint: %w", err)
			}
		}()
	}

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutdown requested")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var errs []error
	if err := srv.Shutdown(shutdownCtx); err != nil {
		errs = append(errs, err)
	}
	if metricsEnabled {
		if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
			errs = append(errs, fmt.Errorf("metrics endpoint: %w", err))
		}
	}
	return errors.Join(errs...)
}

// recordPruneInterval is how often the control plane removes run metadata and
// lesson-loop records past their 90-day retention.
const recordPruneInterval = time.Hour

// factoryReportRefreshInterval is how often the rolling scoreboard gauges are
// recomputed from Postgres for Prometheus.
const factoryReportRefreshInterval = time.Minute

var factoryReportWindows = []struct {
	label  string
	window time.Duration
}{
	{label: "24h", window: 24 * time.Hour},
	{label: "7d", window: 7 * 24 * time.Hour},
	{label: "30d", window: 30 * 24 * time.Hour},
}

func refreshFactoryMetrics(
	ctx context.Context,
	logger *slog.Logger,
	reporter factoryreport.Reporter,
	metricSet *metrics.Metrics,
	interval time.Duration,
) {
	if interval <= 0 {
		interval = factoryReportRefreshInterval
	}
	refresh := func() {
		now := time.Now().UTC()
		for _, window := range factoryReportWindows {
			report, err := reporter.Report(ctx, factoryreport.Query{
				Since: now.Add(-window.window),
				Until: now,
			})
			if err != nil {
				if ctx.Err() == nil {
					logger.Warn("factory report metrics refresh failed", "window", window.label, "error", err)
				}
				continue
			}
			metricSet.SetFactoryReport(window.label, report.MetricValues())
		}
	}
	refresh()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refresh()
		}
	}
}

func pruneLessonRecords(ctx context.Context, logger *slog.Logger, runMeta runmeta.K8s, rejections rejection.K8s) {
	prune := func() {
		if deleted, err := runMeta.Prune(ctx); err != nil {
			logger.Error("prune run metadata failed", "error", err)
		} else if deleted > 0 {
			logger.Info("pruned run metadata", "deleted", deleted)
		}
		if deleted, err := rejections.Prune(ctx); err != nil {
			logger.Error("prune rejection records failed", "error", err)
		} else if deleted > 0 {
			logger.Info("pruned rejection records", "deleted", deleted)
		}
	}
	prune()
	ticker := time.NewTicker(recordPruneInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			prune()
		}
	}
}
