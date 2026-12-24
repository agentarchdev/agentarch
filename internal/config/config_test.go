package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestPort(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		def     int
		want    int
		wantErr bool
	}{
		{name: "unset uses default", env: "", def: DefaultControlPlanePort, want: DefaultControlPlanePort},
		{name: "valid override", env: "9090", def: 8080, want: 9090},
		{name: "lowest valid port", env: "1", def: 8080, want: 1},
		{name: "highest valid port", env: "65535", def: 8080, want: 65535},
		{name: "zero is invalid", env: "0", def: 8080, wantErr: true},
		{name: "too high is invalid", env: "65536", def: 8080, wantErr: true},
		{name: "non-numeric is invalid", env: "http", def: 8080, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PORT", tt.env)
			got, err := Port(tt.def)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Port(%d) with PORT=%q: want error, got %d", tt.def, tt.env, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Port(%d) with PORT=%q: unexpected error: %v", tt.def, tt.env, err)
			}
			if got != tt.want {
				t.Fatalf("Port(%d) with PORT=%q = %d, want %d", tt.def, tt.env, got, tt.want)
			}
		})
	}
}

func TestMetricsAddr(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		want    string
		wantErr bool
	}{
		{name: "unset is off", env: "", want: ""},
		{name: "blank is off", env: "   ", want: ""},
		{name: "port only", env: ":9090", want: ":9090"},
		{name: "host and port", env: "127.0.0.1:9090", want: "127.0.0.1:9090"},
		{name: "surrounding space is trimmed", env: " :9090 ", want: ":9090"},
		{name: "port name is invalid", env: "localhost:http", wantErr: true},
		{name: "missing port is invalid", env: "localhost", wantErr: true},
		{name: "empty port is invalid", env: "localhost:", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("METRICS_ADDR", tt.env)
			got, err := MetricsAddr()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("MetricsAddr() with METRICS_ADDR=%q: want error, got %q", tt.env, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("MetricsAddr() with METRICS_ADDR=%q: unexpected error: %v", tt.env, err)
			}
			if got != tt.want {
				t.Fatalf("MetricsAddr() with METRICS_ADDR=%q = %q, want %q", tt.env, got, tt.want)
			}
		})
	}
}

func TestEnvironment(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		def     string
		want    string
		wantErr bool
	}{
		{name: "unset uses default", env: "", def: EnvDevelopment, want: EnvDevelopment},
		{name: "development", env: "development", def: EnvProduction, want: EnvDevelopment},
		{name: "staging", env: "staging", def: EnvDevelopment, want: EnvStaging},
		{name: "case and space are normalized", env: " Production ", def: EnvDevelopment, want: EnvProduction},
		{name: "unknown is invalid", env: "qa", def: EnvDevelopment, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AGENTARCH_ENV", tt.env)
			got, err := Environment(tt.def)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Environment() with AGENTARCH_ENV=%q: want error, got %q", tt.env, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Environment() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("Environment() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLiteLLMURL(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		want    string
		wantErr bool
	}{
		{name: "unset leaves the stub", env: "", want: ""},
		{name: "http is accepted", env: "http://localhost:4000", want: "http://localhost:4000"},
		{name: "https is accepted", env: "https://proxy.example/v1", want: "https://proxy.example/v1"},
		{name: "trailing slash is trimmed", env: "http://localhost:4000/", want: "http://localhost:4000"},
		{name: "space is trimmed", env: " http://localhost:4000 ", want: "http://localhost:4000"},
		{name: "missing scheme is invalid", env: "localhost:4000", wantErr: true},
		{name: "relative path is invalid", env: "/litellm", wantErr: true},
		{name: "wrong scheme is invalid", env: "ftp://localhost:4000", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("LITELLM_URL", tt.env)
			got, err := LiteLLMURL()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("LiteLLMURL() with LITELLM_URL=%q: want error, got %q", tt.env, got)
				}
				if !strings.Contains(err.Error(), "LITELLM_URL") {
					t.Fatalf("error does not name the field: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("LiteLLMURL() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("LiteLLMURL() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRunKeyTTL(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		want    time.Duration
		wantErr bool
	}{
		{name: "unset uses 24h", env: "", want: DefaultRunKeyTTL},
		{name: "valid override", env: "90m", want: 90 * time.Minute},
		{name: "zero is invalid", env: "0s", wantErr: true},
		{name: "negative is invalid", env: "-1h", wantErr: true},
		{name: "non-duration is invalid", env: "tomorrow", wantErr: true},
		{name: "bare number is invalid", env: "3600", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("RUN_KEY_TTL", tt.env)
			got, err := RunKeyTTL()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("RunKeyTTL() with RUN_KEY_TTL=%q: want error, got %v", tt.env, got)
				}
				if !strings.Contains(err.Error(), "RUN_KEY_TTL") {
					t.Fatalf("error does not name the field: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("RunKeyTTL() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("RunKeyTTL() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRunStartupTimeout(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		want    time.Duration
		wantErr bool
	}{
		{name: "unset uses 15m", env: "", want: DefaultRunStartupTimeout},
		{name: "valid override", env: "2m", want: 2 * time.Minute},
		{name: "zero is invalid", env: "0s", wantErr: true},
		{name: "negative is invalid", env: "-1m", wantErr: true},
		{name: "non-duration is invalid", env: "soon", wantErr: true},
		{name: "bare number is invalid", env: "900", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("RUN_STARTUP_TIMEOUT", tt.env)
			got, err := RunStartupTimeout()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("RunStartupTimeout() with RUN_STARTUP_TIMEOUT=%q: want error, got %v", tt.env, got)
				}
				if !strings.Contains(err.Error(), "RUN_STARTUP_TIMEOUT") {
					t.Fatalf("error does not name the field: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("RunStartupTimeout() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("RunStartupTimeout() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLiteLLMMasterKey(t *testing.T) {
	t.Run("unset is empty", func(t *testing.T) {
		t.Setenv("LITELLM_MASTER_KEY", "")
		if got, err := LiteLLMMasterKey(); err != nil || got != "" {
			t.Fatalf("LiteLLMMasterKey() = %q, %v; want empty, nil", got, err)
		}
	})

	t.Run("value is returned", func(t *testing.T) {
		t.Setenv("LITELLM_MASTER_KEY", "master-secret")
		if got, err := LiteLLMMasterKey(); err != nil || got != "master-secret" {
			t.Fatalf("LiteLLMMasterKey() = %q, %v; want master-secret, nil", got, err)
		}
	})

	t.Run("whitespace is rejected without echoing the value", func(t *testing.T) {
		t.Setenv("LITELLM_MASTER_KEY", "do-not-print me")
		_, err := LiteLLMMasterKey()
		if err == nil {
			t.Fatal("LiteLLMMasterKey() with whitespace: want error")
		}
		if strings.Contains(err.Error(), "do-not-print") {
			t.Fatalf("error echoed the credential: %v", err)
		}
		if !strings.Contains(err.Error(), "LITELLM_MASTER_KEY") {
			t.Fatalf("error does not name the field: %v", err)
		}
	})
}

func TestGrafanaURL(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		want    string
		wantErr bool
	}{
		{name: "unset is empty", env: "", want: ""},
		{name: "http URL", env: "http://localhost:3000", want: "http://localhost:3000"},
		{name: "trailing slash removed", env: "https://grafana.example/", want: "https://grafana.example"},
		{name: "not a URL", env: "grafana.example", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("GRAFANA_URL", test.env)
			got, err := GrafanaURL()
			if test.wantErr {
				if err == nil {
					t.Fatalf("GrafanaURL() = %q, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("GrafanaURL() unexpected error: %v", err)
			}
			if got != test.want {
				t.Fatalf("GrafanaURL() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRuntimeSettings(t *testing.T) {
	t.Run("namespace defaults", func(t *testing.T) {
		t.Setenv("SANDBOX_NAMESPACE", "")
		if got, err := SandboxNamespace(); err != nil || got != DefaultSandboxNamespace {
			t.Fatalf("SandboxNamespace() = %q, %v; want %q, nil", got, err, DefaultSandboxNamespace)
		}
	})
	t.Run("namespace override", func(t *testing.T) {
		t.Setenv("SANDBOX_NAMESPACE", "runs")
		if got, err := SandboxNamespace(); err != nil || got != "runs" {
			t.Fatalf("SandboxNamespace() = %q, %v; want runs, nil", got, err)
		}
	})
	t.Run("template defaults", func(t *testing.T) {
		t.Setenv("SANDBOX_TEMPLATE", "")
		if got, err := SandboxTemplateName(); err != nil || got != DefaultSandboxTemplate {
			t.Fatalf("SandboxTemplateName() = %q, %v; want %q, nil", got, err, DefaultSandboxTemplate)
		}
	})
	t.Run("runtime mode defaults", func(t *testing.T) {
		t.Setenv("RUNTIME_MODE", "")
		if got, err := RuntimeMode(); err != nil || got != "sandbox" {
			t.Fatalf("RuntimeMode() = %q, %v; want sandbox, nil", got, err)
		}
	})
	t.Run("gateway URL defaults", func(t *testing.T) {
		t.Setenv("GATEWAY_URL", "")
		if got, err := GatewayURL(); err != nil || got != DefaultGatewayURL {
			t.Fatalf("GatewayURL() = %q, %v; want %q, nil", got, err, DefaultGatewayURL)
		}
	})
	t.Run("gateway URL must be absolute", func(t *testing.T) {
		t.Setenv("GATEWAY_URL", "agentgateway:8080")
		if _, err := GatewayURL(); err == nil || !strings.Contains(err.Error(), "GATEWAY_URL") {
			t.Fatalf("GatewayURL() error = %v, want one naming GATEWAY_URL", err)
		}
	})
	t.Run("agent OTLP endpoint defaults", func(t *testing.T) {
		t.Setenv("AGENT_OTEL_EXPORTER_OTLP_ENDPOINT", "")
		if got, err := AgentOTLPEndpoint(); err != nil || got != DefaultAgentOTLPEndpoint {
			t.Fatalf("AgentOTLPEndpoint() = %q, %v; want %q, nil", got, err, DefaultAgentOTLPEndpoint)
		}
	})
	t.Run("agent OTLP endpoint override", func(t *testing.T) {
		t.Setenv("AGENT_OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector:4318/")
		if got, err := AgentOTLPEndpoint(); err != nil || got != "http://collector:4318" {
			t.Fatalf("AgentOTLPEndpoint() = %q, %v; want the trimmed override", got, err)
		}
	})
}

func TestLessonSettings(t *testing.T) {
	t.Run("lesson gateway falls back to gateway URL", func(t *testing.T) {
		t.Setenv("LESSON_GATEWAY_URL", "")
		t.Setenv("GATEWAY_URL", "http://gateway.example.test/v1/")
		got, err := LessonGatewayURL()
		if err != nil || got != "http://gateway.example.test/v1" {
			t.Fatalf("LessonGatewayURL() = %q, %v; want the gateway URL", got, err)
		}
	})
	t.Run("lesson gateway defaults to platform gateway", func(t *testing.T) {
		t.Setenv("LESSON_GATEWAY_URL", "")
		t.Setenv("GATEWAY_URL", "")
		got, err := LessonGatewayURL()
		if err != nil || got != DefaultGatewayURL {
			t.Fatalf("LessonGatewayURL() = %q, %v; want %q", got, err, DefaultGatewayURL)
		}
	})
	t.Run("lesson gateway override", func(t *testing.T) {
		t.Setenv("LESSON_GATEWAY_URL", "http://lesson-gateway.example.test/v1/")
		got, err := LessonGatewayURL()
		if err != nil || got != "http://lesson-gateway.example.test/v1" {
			t.Fatalf("LessonGatewayURL() = %q, %v; want trimmed override", got, err)
		}
	})
	t.Run("lesson gateway must be absolute", func(t *testing.T) {
		t.Setenv("LESSON_GATEWAY_URL", "lesson-gateway:8080")
		if _, err := LessonGatewayURL(); err == nil || !strings.Contains(err.Error(), "LESSON_GATEWAY_URL") {
			t.Fatalf("LessonGatewayURL() error = %v, want one naming LESSON_GATEWAY_URL", err)
		}
	})
	t.Run("lesson model defaults", func(t *testing.T) {
		t.Setenv("LESSON_MODEL", "")
		if got, err := LessonModel(); err != nil || got != DefaultLessonModel {
			t.Fatalf("LessonModel() = %q, %v; want %q", got, err, DefaultLessonModel)
		}
	})
	t.Run("lesson model override", func(t *testing.T) {
		t.Setenv("LESSON_MODEL", "lesson-model")
		if got, err := LessonModel(); err != nil || got != "lesson-model" {
			t.Fatalf("LessonModel() = %q, %v; want lesson-model", got, err)
		}
	})
	t.Run("lesson model must not contain whitespace", func(t *testing.T) {
		t.Setenv("LESSON_MODEL", "bad model")
		if _, err := LessonModel(); err == nil || !strings.Contains(err.Error(), "LESSON_MODEL") {
			t.Fatalf("LessonModel() error = %v, want one naming LESSON_MODEL", err)
		}
	})
}

func TestClaimsSettings(t *testing.T) {
	t.Run("issuer and audience default", func(t *testing.T) {
		t.Setenv("AGENTARCH_CLAIMS_ISSUER", "")
		t.Setenv("AGENTARCH_CLAIMS_AUDIENCE", "")
		issuer, err := ClaimsIssuer()
		if err != nil || issuer != DefaultClaimsIssuer {
			t.Fatalf("ClaimsIssuer() = %q, %v; want %q", issuer, err, DefaultClaimsIssuer)
		}
		audience, err := ClaimsAudience()
		if err != nil || audience != DefaultClaimsAudience {
			t.Fatalf("ClaimsAudience() = %q, %v; want %q", audience, err, DefaultClaimsAudience)
		}
	})
	t.Run("private key is accepted verbatim", func(t *testing.T) {
		const pemKey = "-----BEGIN EC PRIVATE KEY-----\nabc\n-----END EC PRIVATE KEY-----"
		t.Setenv("AGENTARCH_CLAIMS_PRIVATE_KEY", pemKey)
		if got, err := ClaimsPrivateKey(); err != nil || got != pemKey {
			t.Fatalf("ClaimsPrivateKey() = %q, %v; want the PEM value", got, err)
		}
	})
	t.Run("private key file is optional", func(t *testing.T) {
		t.Setenv("AGENTARCH_CLAIMS_PRIVATE_KEY_FILE", "")
		if got, err := ClaimsPrivateKeyFile(); err != nil || got != "" {
			t.Fatalf("ClaimsPrivateKeyFile() = %q, %v; want empty, nil", got, err)
		}
	})
}

func TestServiceTokens(t *testing.T) {
	t.Run("unset is empty", func(t *testing.T) {
		t.Setenv("CONTROL_PLANE_DEV_AUTH_TOKEN", "")
		t.Setenv("INTERNAL_SERVICE_TOKEN", "")
		t.Setenv("GITHUB_WEBHOOK_SECRET", "")
		t.Setenv("GITHUB_PULL_WEBHOOK_SECRET", "")
		if got, err := DevAuthToken(); err != nil || got != "" {
			t.Fatalf("DevAuthToken() = %q, %v; want empty, nil", got, err)
		}
		if got, err := InternalServiceToken(); err != nil || got != "" {
			t.Fatalf("InternalServiceToken() = %q, %v; want empty, nil", got, err)
		}
		if got, err := GitHubWebhookSecret(); err != nil || got != "" {
			t.Fatalf("GitHubWebhookSecret() = %q, %v; want empty, nil", got, err)
		}
		if got, err := GitHubPullWebhookSecret(); err != nil || got != "" {
			t.Fatalf("GitHubPullWebhookSecret() = %q, %v; want empty, nil", got, err)
		}
	})

	t.Run("values are returned", func(t *testing.T) {
		t.Setenv("CONTROL_PLANE_DEV_AUTH_TOKEN", "dev-secret")
		t.Setenv("INTERNAL_SERVICE_TOKEN", "internal-secret")
		t.Setenv("GITHUB_WEBHOOK_SECRET", "hook-secret")
		t.Setenv("GITHUB_PULL_WEBHOOK_SECRET", "pull-hook-secret")
		if got, err := DevAuthToken(); err != nil || got != "dev-secret" {
			t.Fatalf("DevAuthToken() = %q, %v; want dev-secret, nil", got, err)
		}
		if got, err := InternalServiceToken(); err != nil || got != "internal-secret" {
			t.Fatalf("InternalServiceToken() = %q, %v; want internal-secret, nil", got, err)
		}
		if got, err := GitHubWebhookSecret(); err != nil || got != "hook-secret" {
			t.Fatalf("GitHubWebhookSecret() = %q, %v; want hook-secret, nil", got, err)
		}
		if got, err := GitHubPullWebhookSecret(); err != nil || got != "pull-hook-secret" {
			t.Fatalf("GitHubPullWebhookSecret() = %q, %v; want pull-hook-secret, nil", got, err)
		}
	})

	t.Run("whitespace is rejected without echoing the value", func(t *testing.T) {
		t.Setenv("CONTROL_PLANE_DEV_AUTH_TOKEN", "do-not-print me")
		_, err := DevAuthToken()
		if err == nil {
			t.Fatal("DevAuthToken() with whitespace: want error")
		}
		if strings.Contains(err.Error(), "do-not-print") {
			t.Fatalf("error echoed the credential: %v", err)
		}
		if !strings.Contains(err.Error(), "CONTROL_PLANE_DEV_AUTH_TOKEN") {
			t.Fatalf("error does not name the field: %v", err)
		}
	})

	t.Run("pull webhook secret rejects whitespace without echoing", func(t *testing.T) {
		t.Setenv("GITHUB_PULL_WEBHOOK_SECRET", "pull-do-not-print me")
		_, err := GitHubPullWebhookSecret()
		if err == nil {
			t.Fatal("GitHubPullWebhookSecret() with whitespace: want error")
		}
		if strings.Contains(err.Error(), "pull-do-not-print") {
			t.Fatalf("error echoed the credential: %v", err)
		}
		if !strings.Contains(err.Error(), "GITHUB_PULL_WEBHOOK_SECRET") {
			t.Fatalf("error does not name the field: %v", err)
		}
	})
}

func TestGitHubBoardLogins(t *testing.T) {
	t.Run("unset is empty", func(t *testing.T) {
		t.Setenv("GITHUB_BOARD_LOGINS", "")
		got, err := GitHubBoardLogins()
		if err != nil || len(got) != 0 {
			t.Fatalf("GitHubBoardLogins() = %v, %v; want empty, nil", got, err)
		}
	})
	t.Run("comma separated values are trimmed and deduplicated", func(t *testing.T) {
		t.Setenv("GITHUB_BOARD_LOGINS", " agentarch-board , Another-Board, agentarch-board, ")
		got, err := GitHubBoardLogins()
		if err != nil {
			t.Fatalf("GitHubBoardLogins() unexpected error: %v", err)
		}
		if len(got) != 2 || got[0] != "agentarch-board" || got[1] != "Another-Board" {
			t.Fatalf("GitHubBoardLogins() = %v, want [agentarch-board Another-Board]", got)
		}
	})
	t.Run("internal whitespace is rejected without echoing", func(t *testing.T) {
		t.Setenv("GITHUB_BOARD_LOGINS", "board login")
		_, err := GitHubBoardLogins()
		if err == nil || !strings.Contains(err.Error(), "GITHUB_BOARD_LOGINS") {
			t.Fatalf("GitHubBoardLogins() = %v, want an error naming GITHUB_BOARD_LOGINS", err)
		}
		if strings.Contains(err.Error(), "board login") {
			t.Fatalf("error echoed the value: %v", err)
		}
	})
}

func TestTemporalHostPort(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		want    string
		wantErr bool
	}{
		{name: "unset uses the local default", env: "", want: DefaultTemporalHostPort},
		{name: "in-cluster service", env: "temporal-frontend:7233", want: "temporal-frontend:7233"},
		{name: "missing port is invalid", env: "temporal-frontend", wantErr: true},
		{name: "missing host is invalid", env: ":7233", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TEMPORAL_HOSTPORT", tt.env)
			got, err := TemporalHostPort()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("TemporalHostPort() with TEMPORAL_HOSTPORT=%q: want error, got %q", tt.env, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("TemporalHostPort() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("TemporalHostPort() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTemporalNamespaceAndQueue(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		t.Setenv("TEMPORAL_NAMESPACE", "")
		t.Setenv("TEMPORAL_TASK_QUEUE", "")
		namespace, err := TemporalNamespace()
		if err != nil || namespace != DefaultTemporalNamespace {
			t.Fatalf("TemporalNamespace() = %q, %v; want %q", namespace, err, DefaultTemporalNamespace)
		}
		queue, err := TemporalTaskQueue()
		if err != nil || queue != DefaultTemporalTaskQueue {
			t.Fatalf("TemporalTaskQueue() = %q, %v; want %q", queue, err, DefaultTemporalTaskQueue)
		}
	})

	t.Run("whitespace is rejected", func(t *testing.T) {
		t.Setenv("TEMPORAL_NAMESPACE", "two words")
		if _, err := TemporalNamespace(); err == nil {
			t.Fatal("TemporalNamespace() accepted whitespace")
		}
		t.Setenv("TEMPORAL_TASK_QUEUE", "two words")
		if _, err := TemporalTaskQueue(); err == nil {
			t.Fatal("TemporalTaskQueue() accepted whitespace")
		}
	})
}

func TestWorkflowWorker(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		want    bool
		wantErr bool
	}{
		{name: "unset is off", env: "", want: false},
		{name: "true", env: "true", want: true},
		{name: "1", env: "1", want: true},
		{name: "false", env: "false", want: false},
		{name: "invalid", env: "yes please", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WORKFLOW_WORKER", tt.env)
			got, err := WorkflowWorker()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("WorkflowWorker() with WORKFLOW_WORKER=%q: want error", tt.env)
				}
				return
			}
			if err != nil {
				t.Fatalf("WorkflowWorker() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("WorkflowWorker() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFactorySourceDir(t *testing.T) {
	t.Setenv("FACTORY_SOURCE_DIR", "  /factory/source  ")
	got, err := FactorySourceDir()
	if err != nil {
		t.Fatalf("FactorySourceDir() unexpected error: %v", err)
	}
	if got != "/factory/source" {
		t.Fatalf("FactorySourceDir() = %q, want /factory/source", got)
	}

	t.Setenv("FACTORY_SOURCE_DIR", "")
	if got, err := FactorySourceDir(); err != nil || got != "" {
		t.Fatalf("FactorySourceDir() = %q, %v; want empty and no error", got, err)
	}
}

func TestFactorySyncInterval(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		want    time.Duration
		wantErr bool
	}{
		{name: "unset uses default", env: "", want: DefaultFactorySyncInterval},
		{name: "valid override", env: "2s", want: 2 * time.Second},
		{name: "zero is invalid", env: "0s", wantErr: true},
		{name: "negative is invalid", env: "-1s", wantErr: true},
		{name: "not a duration is invalid", env: "often", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("FACTORY_SYNC_INTERVAL", tt.env)
			got, err := FactorySyncInterval()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("FactorySyncInterval() with %q: want error", tt.env)
				}
				return
			}
			if err != nil {
				t.Fatalf("FactorySyncInterval() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("FactorySyncInterval() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFactoryWorkspaces(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		want    []string
		wantErr bool
	}{
		{name: "unset is none", env: "", want: []string{}},
		{name: "one", env: "ws-a", want: []string{"ws-a"}},
		{name: "several trimmed", env: " ws-a, ws-b ", want: []string{"ws-a", "ws-b"}},
		{name: "empty entry", env: "ws-a,,ws-b", wantErr: true},
		{name: "whitespace inside", env: "ws a", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("FACTORY_WORKSPACES", tt.env)
			got, err := FactoryWorkspaces()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("FactoryWorkspaces() with %q: want error", tt.env)
				}
				return
			}
			if err != nil {
				t.Fatalf("FactoryWorkspaces() unexpected error: %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("FactoryWorkspaces() = %v, want %v", got, tt.want)
			}
			if len(tt.want) == 0 && got == nil {
				t.Fatal("FactoryWorkspaces() returned nil; want an explicit empty allow-list")
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("FactoryWorkspaces() = %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func TestAllowedImageRegistriesAndMCPHosts(t *testing.T) {
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", " ghcr.io , quay.io ")
	registries, err := AllowedImageRegistries()
	if err != nil {
		t.Fatalf("AllowedImageRegistries() unexpected error: %v", err)
	}
	if len(registries) != 2 || registries[0] != "ghcr.io" || registries[1] != "quay.io" {
		t.Fatalf("AllowedImageRegistries() = %v, want the trimmed list", registries)
	}

	t.Setenv("MCP_ALLOWED_HOSTS", "")
	hosts, err := MCPAllowedHosts()
	if err != nil {
		t.Fatalf("MCPAllowedHosts() unexpected error: %v", err)
	}
	if hosts == nil || len(hosts) != 0 {
		t.Fatalf("MCPAllowedHosts() = %v, want an explicit empty list", hosts)
	}

	t.Setenv("MCP_ALLOWED_HOSTS", "mcp.acme.internal,,other")
	if _, err := MCPAllowedHosts(); err == nil {
		t.Fatal("MCPAllowedHosts() with an empty entry: want an error")
	}
}

func TestRuntimeHarnessBase(t *testing.T) {
	t.Setenv("RUNTIME_HARNESS_BASE", "")
	if got, err := RuntimeHarnessBase(); err != nil || got != "" {
		t.Fatalf("RuntimeHarnessBase() = %q, %v; want empty", got, err)
	}
	base := "ghcr.io/agentarchdev/agentarch/harness-base@sha256:" + strings.Repeat("a", 64)
	t.Setenv("RUNTIME_HARNESS_BASE", "  "+base+"  ")
	if got, err := RuntimeHarnessBase(); err != nil || got != base {
		t.Fatalf("RuntimeHarnessBase() = %q, %v; want %q", got, err, base)
	}
	t.Setenv("RUNTIME_HARNESS_BASE", "ghcr.io/agentarchdev/agentarch/harness-base:latest")
	if got, err := RuntimeHarnessBase(); err != nil || got != "ghcr.io/agentarchdev/agentarch/harness-base:latest" {
		// Shape enforcement belongs to the factory loader; config only trims
		// and rejects whitespace.
		t.Fatalf("RuntimeHarnessBase() = %q, %v", got, err)
	}
	t.Setenv("RUNTIME_HARNESS_BASE", "ghcr.io/agentarchdev/agentarch/harness-base@sha256:"+strings.Repeat("a", 64)+" extra")
	if _, err := RuntimeHarnessBase(); err == nil {
		t.Fatal("RuntimeHarnessBase() with whitespace inside: want an error")
	}
	for _, fill := range []string{"0", "f", "F"} {
		t.Setenv("RUNTIME_HARNESS_BASE", "ghcr.io/agentarchdev/agentarch/harness-base@sha256:"+strings.Repeat(fill, 64))
		if _, err := RuntimeHarnessBase(); err == nil || !strings.Contains(err.Error(), "placeholder") {
			t.Fatalf("RuntimeHarnessBase() with placeholder %q = %v, want a placeholder error", fill, err)
		}
	}
}

func TestAllowedImageRegistriesRejectsMalformedEntries(t *testing.T) {
	for _, entry := range []string{
		"https://ghcr.io/acme",
		"ghcr.io /acme",
		"ghcr.io/acme/",
		"/acme/runtimes",
		"ghcr.io:0/acme",
		"ghcr.io:70000/acme",
		"ghcr.io/acme//runtimes",
		"ghcr.io/acme/@bad",
	} {
		t.Run(entry, func(t *testing.T) {
			t.Setenv("ALLOWED_IMAGE_REGISTRIES", entry)
			if _, err := AllowedImageRegistries(); err == nil {
				t.Fatalf("AllowedImageRegistries(%q) succeeded, want error", entry)
			}
		})
	}
	t.Setenv("ALLOWED_IMAGE_REGISTRIES", "ghcr.io/acme,registry.example.com:5000/team")
	registries, err := AllowedImageRegistries()
	if err != nil || len(registries) != 2 {
		t.Fatalf("AllowedImageRegistries() = %v, %v", registries, err)
	}
}

func TestRuntimeBuilderProviderAndAliases(t *testing.T) {
	clear := []string{
		"RUNTIME_BUILDER_ENABLED", "RUNTIME_BUILD_PROVIDER",
		"RUNTIME_IMAGE_REGISTRY", "RUNTIME_BUILD_REGISTRY",
		"RUNTIME_IMAGE_PREFIX", "RUNTIME_BUILD_IMAGE_PREFIX",
		"RUNTIME_HARNESS_BASE", "ALLOWED_IMAGE_REGISTRIES",
		"RUNTIME_BUILD_PLATFORM_REPOSITORY", "RUNTIME_BUILD_WORKFLOW_REF",
		"RUNTIME_BUILD_WORKFLOW_FILE", "RUNTIME_BUILD_CONFIG_REPOSITORY",
		"RUNTIME_BUILD_CONFIG_REPOSITORIES", "RUNTIME_BUILD_APP_SECRET",
		"RUNTIME_BUILD_ALLOWED_PRINCIPALS", "RUNTIME_BUILD_CONCURRENCY",
		"RUNTIME_BUILD_TIMEOUT", "RUNTIME_BUILD_POLL_INTERVAL",
	}
	setEnv := func(t *testing.T, env map[string]string) {
		t.Helper()
		for _, name := range clear {
			t.Setenv(name, "")
		}
		for name, value := range env {
			t.Setenv(name, value)
		}
	}
	validBase := "registry.internal.example.com:5000/team/harness-base@sha256:" + strings.Repeat("a", 64)

	t.Run("disabled defaults to none and template defaults", func(t *testing.T) {
		setEnv(t, map[string]string{})
		cfg, err := RuntimeBuilder()
		if err != nil {
			t.Fatalf("RuntimeBuilder() error: %v", err)
		}
		if cfg.Enabled || cfg.Provider != "none" || cfg.Registry != "ghcr.io" || cfg.ImagePrefix != "agentarchdev/agentarch/runtimes" {
			t.Fatalf("RuntimeBuilder() = %+v", cfg)
		}
	})

	t.Run("enabled omitted provider normalizes to github", func(t *testing.T) {
		setEnv(t, map[string]string{"RUNTIME_BUILDER_ENABLED": "true", "RUNTIME_HARNESS_BASE": validBase})
		cfg, err := RuntimeBuilder()
		if err != nil {
			t.Fatalf("RuntimeBuilder() error: %v", err)
		}
		if !cfg.Enabled || cfg.Provider != "github" || !cfg.EffectiveEnabled() {
			t.Fatalf("RuntimeBuilder() = %+v", cfg)
		}
		if cfg.HarnessBase != validBase {
			t.Fatalf("harness base = %q", cfg.HarnessBase)
		}
	})

	t.Run("provider uppercase normalized", func(t *testing.T) {
		setEnv(t, map[string]string{"RUNTIME_BUILDER_ENABLED": "true", "RUNTIME_BUILD_PROVIDER": " GitHub "})
		cfg, err := RuntimeBuilder()
		if err != nil || cfg.Provider != "github" {
			t.Fatalf("RuntimeBuilder() = %+v, %v", cfg, err)
		}
	})

	t.Run("enabled true provider none fails closed", func(t *testing.T) {
		setEnv(t, map[string]string{"RUNTIME_BUILDER_ENABLED": "true", "RUNTIME_BUILD_PROVIDER": "none"})
		_, err := RuntimeBuilder()
		const want = `invalid RUNTIME_BUILD_PROVIDER "none": runtimeBuilder.enabled=true requires provider=github`
		if err == nil || err.Error() != want {
			t.Fatalf("RuntimeBuilder() error = %v, want %q", err, want)
		}
	})

	t.Run("disabled provider none accepted", func(t *testing.T) {
		setEnv(t, map[string]string{"RUNTIME_BUILDER_ENABLED": "false", "RUNTIME_BUILD_PROVIDER": "none"})
		cfg, err := RuntimeBuilder()
		if err != nil || cfg.Enabled || cfg.Provider != "none" || cfg.EffectiveEnabled() {
			t.Fatalf("RuntimeBuilder() = %+v, %v", cfg, err)
		}
	})

	t.Run("unknown provider rejected", func(t *testing.T) {
		setEnv(t, map[string]string{"RUNTIME_BUILD_PROVIDER": "gitlab"})
		if _, err := RuntimeBuilder(); err == nil || !strings.Contains(err.Error(), "RUNTIME_BUILD_PROVIDER") {
			t.Fatalf("RuntimeBuilder() error = %v, want provider error", err)
		}
	})

	t.Run("canonical wins over empty legacy", func(t *testing.T) {
		setEnv(t, map[string]string{
			"RUNTIME_IMAGE_REGISTRY": "registry.example.com:5000",
			"RUNTIME_IMAGE_PREFIX":   "team",
		})
		cfg, err := RuntimeBuilder()
		if err != nil || cfg.Registry != "registry.example.com:5000" || cfg.ImagePrefix != "team" {
			t.Fatalf("RuntimeBuilder() = %+v, %v", cfg, err)
		}
	})

	t.Run("legacy alias accepted", func(t *testing.T) {
		setEnv(t, map[string]string{
			"RUNTIME_BUILD_REGISTRY":     "registry.example.com:5000",
			"RUNTIME_BUILD_IMAGE_PREFIX": "team",
		})
		cfg, err := RuntimeBuilder()
		if err != nil || cfg.Registry != "registry.example.com:5000" || cfg.ImagePrefix != "team" {
			t.Fatalf("RuntimeBuilder() = %+v, %v", cfg, err)
		}
	})

	t.Run("equal aliases accepted", func(t *testing.T) {
		setEnv(t, map[string]string{
			"RUNTIME_IMAGE_REGISTRY":     "registry.example.com:5000",
			"RUNTIME_BUILD_REGISTRY":     "registry.example.com:5000",
			"RUNTIME_IMAGE_PREFIX":       "team",
			"RUNTIME_BUILD_IMAGE_PREFIX": "team",
		})
		cfg, err := RuntimeBuilder()
		if err != nil || cfg.Registry != "registry.example.com:5000" || cfg.ImagePrefix != "team" {
			t.Fatalf("RuntimeBuilder() = %+v, %v", cfg, err)
		}
	})

	t.Run("registry alias conflict rejected", func(t *testing.T) {
		setEnv(t, map[string]string{
			"RUNTIME_IMAGE_REGISTRY": "registry-a.example.com",
			"RUNTIME_BUILD_REGISTRY": "registry-b.example.com",
		})
		if _, err := RuntimeBuilder(); err == nil || !strings.Contains(err.Error(), "RUNTIME_IMAGE_REGISTRY") || !strings.Contains(err.Error(), "RUNTIME_BUILD_REGISTRY") {
			t.Fatalf("RuntimeBuilder() error = %v, want alias conflict", err)
		}
	})

	t.Run("prefix alias conflict rejected", func(t *testing.T) {
		setEnv(t, map[string]string{
			"RUNTIME_IMAGE_PREFIX":       "team-a",
			"RUNTIME_BUILD_IMAGE_PREFIX": "team-b",
		})
		if _, err := RuntimeBuilder(); err == nil || !strings.Contains(err.Error(), "RUNTIME_IMAGE_PREFIX") || !strings.Contains(err.Error(), "RUNTIME_BUILD_IMAGE_PREFIX") {
			t.Fatalf("RuntimeBuilder() error = %v, want alias conflict", err)
		}
	})

	t.Run("malformed harness base rejected", func(t *testing.T) {
		setEnv(t, map[string]string{"RUNTIME_HARNESS_BASE": "ghcr.io/agentarchdev/agentarch/harness-base:latest"})
		if _, err := RuntimeBuilder(); err == nil || !strings.Contains(err.Error(), "invalid RUNTIME_HARNESS_BASE") {
			t.Fatalf("RuntimeBuilder() error = %v, want invalid harness base", err)
		}
	})

	t.Run("malformed allow-list rejected", func(t *testing.T) {
		setEnv(t, map[string]string{"ALLOWED_IMAGE_REGISTRIES": "ghcr.io/acme/"})
		if _, err := RuntimeBuilder(); err == nil || !strings.Contains(err.Error(), "ALLOWED_IMAGE_REGISTRIES") {
			t.Fatalf("RuntimeBuilder() error = %v, want allow-list error", err)
		}
	})
}

func TestPolicyCeilings(t *testing.T) {
	t.Setenv("POLICY_MAX_TIMEOUT_SECONDS", "")
	t.Setenv("POLICY_MAX_BUDGET_USD", "")
	timeout, err := PolicyMaxTimeoutSeconds()
	if err != nil || timeout != DefaultPolicyMaxTimeoutSeconds {
		t.Fatalf("PolicyMaxTimeoutSeconds() = %d, %v; want the default", timeout, err)
	}
	budget, err := PolicyMaxBudgetUSD()
	if err != nil || budget != DefaultPolicyMaxBudgetUSD {
		t.Fatalf("PolicyMaxBudgetUSD() = %v, %v; want the default", budget, err)
	}

	t.Setenv("POLICY_MAX_TIMEOUT_SECONDS", "600")
	t.Setenv("POLICY_MAX_BUDGET_USD", "2.5")
	timeout, err = PolicyMaxTimeoutSeconds()
	if err != nil || timeout != 600 {
		t.Fatalf("PolicyMaxTimeoutSeconds() = %d, %v; want 600", timeout, err)
	}
	budget, err = PolicyMaxBudgetUSD()
	if err != nil || budget != 2.5 {
		t.Fatalf("PolicyMaxBudgetUSD() = %v, %v; want 2.5", budget, err)
	}

	t.Setenv("POLICY_MAX_TIMEOUT_SECONDS", "not-a-number")
	if _, err := PolicyMaxTimeoutSeconds(); err == nil {
		t.Fatal("PolicyMaxTimeoutSeconds() with a bad value: want an error")
	}
	t.Setenv("POLICY_MAX_BUDGET_USD", "-1")
	if _, err := PolicyMaxBudgetUSD(); err == nil {
		t.Fatal("PolicyMaxBudgetUSD() with a negative value: want an error")
	}
}

func TestEgressProxyURL(t *testing.T) {
	t.Run("unset uses the platform default", func(t *testing.T) {
		t.Setenv("EGRESS_PROXY_URL", "")
		// t.Setenv marks the variable as set, so clear it for this case.
		os.Unsetenv("EGRESS_PROXY_URL")
		got, err := EgressProxyURL()
		if err != nil {
			t.Fatalf("EgressProxyURL: %v", err)
		}
		if got != DefaultEgressProxyURL {
			t.Fatalf("EgressProxyURL = %q, want %q", got, DefaultEgressProxyURL)
		}
	})
	t.Run("explicit empty disables injection", func(t *testing.T) {
		t.Setenv("EGRESS_PROXY_URL", "")
		got, err := EgressProxyURL()
		if err != nil {
			t.Fatalf("EgressProxyURL: %v", err)
		}
		if got != "" {
			t.Fatalf("EgressProxyURL = %q, want empty", got)
		}
	})
	t.Run("override is trimmed", func(t *testing.T) {
		t.Setenv("EGRESS_PROXY_URL", "http://proxy.example:3128/")
		got, err := EgressProxyURL()
		if err != nil {
			t.Fatalf("EgressProxyURL: %v", err)
		}
		if got != "http://proxy.example:3128" {
			t.Fatalf("EgressProxyURL = %q, want the URL without a trailing slash", got)
		}
	})
	for _, raw := range []string{"proxy.example:3128", "ftp://proxy.example", "http://"} {
		t.Run("invalid "+raw, func(t *testing.T) {
			t.Setenv("EGRESS_PROXY_URL", raw)
			if _, err := EgressProxyURL(); err == nil {
				t.Fatalf("EgressProxyURL with %q: want error, got nil", raw)
			}
		})
	}
}

func TestEgressNoProxy(t *testing.T) {
	t.Setenv("EGRESS_NO_PROXY", "")
	if got := EgressNoProxy(); got != DefaultEgressNoProxy {
		t.Fatalf("EgressNoProxy with empty env = %q, want the default", got)
	}
	t.Setenv("EGRESS_NO_PROXY", "gateway.internal,.svc")
	if got := EgressNoProxy(); got != "gateway.internal,.svc" {
		t.Fatalf("EgressNoProxy = %q, want the configured value", got)
	}
}

// The host's control plane talks to the gateway through a port-forward, while
// a run pod reaches the same gateway by its in-cluster name. RUN_GATEWAY_URL
// separates them; unset, it is just GATEWAY_URL.
func TestRunGatewayURL(t *testing.T) {
	tests := []struct {
		name    string
		gateway string
		run     string
		want    string
		wantErr bool
	}{
		{name: "unset falls back to the gateway url", gateway: "http://127.0.0.1:16143/v1", want: "http://127.0.0.1:16143/v1"},
		{name: "both unset is the platform default", want: DefaultGatewayURL},
		{name: "set wins over the gateway url",
			gateway: "http://127.0.0.1:16143/v1",
			run:     "http://agentgateway.agentgateway-system.svc/v1",
			want:    "http://agentgateway.agentgateway-system.svc/v1"},
		{name: "set alone is enough", run: "http://10.0.0.5/v1", want: "http://10.0.0.5/v1"},
		{name: "https is accepted", run: "https://runs.example/v1", want: "https://runs.example/v1"},
		{name: "trailing slash is trimmed", run: "http://10.0.0.5/v1/", want: "http://10.0.0.5/v1"},
		{name: "missing scheme is invalid", run: "10.0.0.5/v1", wantErr: true},
		{name: "wrong scheme is invalid", run: "ftp://10.0.0.5/v1", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GATEWAY_URL", tt.gateway)
			t.Setenv("RUN_GATEWAY_URL", tt.run)
			got, err := RunGatewayURL()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("RunGatewayURL() with RUN_GATEWAY_URL=%q: want error, got %q", tt.run, got)
				}
				if !strings.Contains(err.Error(), "RUN_GATEWAY_URL") {
					t.Fatalf("error does not name the field: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("RunGatewayURL() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("RunGatewayURL() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBoardOutboxSettings(t *testing.T) {
	t.Setenv("BOARD_OUTBOX_ENABLED", "")
	if enabled, err := BoardOutboxEnabled(); err != nil || !enabled {
		t.Fatalf("default BoardOutboxEnabled() = %v, %v, want true", enabled, err)
	}
	t.Setenv("BOARD_OUTBOX_ENABLED", "false")
	if enabled, err := BoardOutboxEnabled(); err != nil || enabled {
		t.Fatalf("BoardOutboxEnabled(false) = %v, %v", enabled, err)
	}
	t.Setenv("BOARD_OUTBOX_ENABLED", "sometimes")
	if _, err := BoardOutboxEnabled(); err == nil {
		t.Fatal("BoardOutboxEnabled(sometimes) error = nil, want refusal")
	}
	t.Setenv("BOARD_OUTBOX_RATE_PER_SECOND", "")
	if rate, err := BoardOutboxRatePerSecond(); err != nil || rate != 2 {
		t.Fatalf("default BoardOutboxRatePerSecond() = %v, %v, want 2", rate, err)
	}
	for _, raw := range []string{"0", "-1", "1000", "fast"} {
		t.Setenv("BOARD_OUTBOX_RATE_PER_SECOND", raw)
		if _, err := BoardOutboxRatePerSecond(); err == nil {
			t.Fatalf("BoardOutboxRatePerSecond(%q) error = nil, want refusal", raw)
		}
	}
}

func TestBoardPullerSettings(t *testing.T) {
	t.Setenv("BOARD_PULLER_ENABLED", "")
	enabled, err := BoardPullerEnabled()
	if err != nil || enabled {
		t.Fatalf("BoardPullerEnabled default = %v, %v; want false", enabled, err)
	}
	t.Setenv("BOARD_PULLER_ENABLED", "true")
	if enabled, err = BoardPullerEnabled(); err != nil || !enabled {
		t.Fatalf("BoardPullerEnabled true = %v, %v", enabled, err)
	}
	t.Setenv("BOARD_PULLER_ENABLED", "sometimes")
	if _, err := BoardPullerEnabled(); err == nil || !strings.Contains(err.Error(), "BOARD_PULLER_ENABLED") {
		t.Fatalf("BoardPullerEnabled invalid error = %v", err)
	}
	t.Setenv("BOARD_PULLER_INTERVAL", "")
	if interval, err := BoardPullerInterval(); err != nil || interval != DefaultBoardPullerInterval {
		t.Fatalf("BoardPullerInterval default = %v, %v", interval, err)
	}
	t.Setenv("BOARD_PULLER_INTERVAL", "500ms")
	if _, err := BoardPullerInterval(); err == nil || !strings.Contains(err.Error(), "BOARD_PULLER_INTERVAL") {
		t.Fatalf("BoardPullerInterval too small error = %v", err)
	}
	t.Setenv("BOARD_PULLER_INTERVAL", "45s")
	if interval, err := BoardPullerInterval(); err != nil || interval != 45*time.Second {
		t.Fatalf("BoardPullerInterval 45s = %v, %v", interval, err)
	}
}
