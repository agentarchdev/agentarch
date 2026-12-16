package k8s

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestValidateInitImage(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	tests := []struct {
		name    string
		image   string
		wantErr bool
	}{
		{name: "default busybox tag", image: "busybox:1.36"},
		{name: "registry with port and tag", image: "registry.example:5000/agentarch/egress-settle:1.2.3"},
		{name: "localhost with port and tag", image: "localhost:5000/busybox:1.36"},
		{name: "digest pinned", image: "ghcr.io/agentarchdev/agentarch/egress-settle@" + digest},
		{name: "tag and digest", image: "ghcr.io/agentarchdev/agentarch/egress-settle:1.2.3@" + digest},
		{name: "empty", image: "", wantErr: true},
		{name: "bare name", image: "busybox", wantErr: true},
		{name: "untagged registry repository", image: "registry.example:5000/agentarch/egress-settle", wantErr: true},
		{name: "empty tag", image: "busybox:", wantErr: true},
		{name: "bad tag", image: "busybox:bad tag", wantErr: true},
		{name: "short digest", image: "busybox@sha256:abcd", wantErr: true},
		{name: "uppercase digest", image: "busybox@sha256:" + strings.Repeat("A", 64), wantErr: true},
		{name: "wrong digest algorithm", image: "busybox@sha512:" + strings.Repeat("a", 64), wantErr: true},
		{name: "uppercase repository", image: "Busybox:1.36", wantErr: true},
		{name: "double slash", image: "registry.example/agentarch//egress-settle:1.2.3", wantErr: true},
		{name: "leading slash", image: "/busybox:1.36", wantErr: true},
		{name: "whitespace", image: " busybox:1.36", wantErr: true},
		{name: "double at", image: "busybox:1.36@sha256:" + strings.Repeat("a", 64) + "@x", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateInitImage(tt.image)
			if tt.wantErr && err == nil {
				t.Fatalf("ValidateInitImage(%q) = nil, want error", tt.image)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("ValidateInitImage(%q) unexpected error: %v", tt.image, err)
			}
		})
	}
}

func TestNewRejectsInvalidInitImage(t *testing.T) {
	client := newFakeClient(t, templateObject())
	_, err := New(Config{
		Client:       client,
		Namespace:    testNamespace,
		TemplateName: testTemplate,
		GatewayURL:   testGatewayURL,
		OTLPEndpoint: testOTLPEndpoint,
		InitImage:    "busybox",
	})
	if err == nil {
		t.Fatal("New() accepted an untagged init image")
	}
	if !strings.Contains(err.Error(), "init image") {
		t.Fatalf("error %q does not describe the invalid init image", err)
	}
}

func TestCreateUsesConfiguredInitImage(t *testing.T) {
	image := "ghcr.io/agentarchdev/agentarch/egress-settle@sha256:" + strings.Repeat("b", 64)
	client := newFakeClient(t, templateObject())
	adapter, err := New(Config{
		Client:       client,
		Namespace:    testNamespace,
		TemplateName: testTemplate,
		GatewayURL:   testGatewayURL,
		OTLPEndpoint: testOTLPEndpoint,
		InitImage:    image,
		Now:          func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}
	ctx := context.Background()
	if _, err := adapter.Create(ctx, testRequest()); err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}
	created, err := client.Resource(sandboxGVR).Namespace(testNamespace).
		Get(ctx, "run-"+testRunID, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Sandbox: %v", err)
	}
	initContainers, found, err := unstructured.NestedSlice(created.Object, "spec", "podTemplate", "spec", "initContainers")
	if err != nil || !found || len(initContainers) != 1 {
		t.Fatalf("initContainers = %#v (found=%v err=%v), want one entry", initContainers, found, err)
	}
	container, ok := initContainers[0].(map[string]any)
	if !ok {
		t.Fatalf("initContainers[0] is not an object: %T", initContainers[0])
	}
	if got, _, _ := unstructured.NestedString(container, "name"); got != egressSettleInitName {
		t.Errorf("init container name = %q, want %q", got, egressSettleInitName)
	}
	if got, _, _ := unstructured.NestedString(container, "image"); got != image {
		t.Errorf("init container image = %q, want %q", got, image)
	}
}
