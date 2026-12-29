package factory

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestReaderListVersionsReturnsRetainedSnapshotsNewestFirst(t *testing.T) {
	const namespace = "control-plane"
	client := fake.NewSimpleClientset()
	ctx := context.Background()
	objects := []*corev1.ConfigMap{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: PointerName("ws-1"), Namespace: namespace,
				Labels: map[string]string{LabelKind: KindPointer, LabelWorkspace: "ws-1"},
			},
			Data: map[string]string{"current": "snap-v2", DataVersion: "v2"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "snap-v1", Namespace: namespace,
				Labels: map[string]string{LabelKind: KindSnapshot, LabelWorkspace: "ws-1", LabelVersion: "v1"},
				Annotations: map[string]string{
					AnnotationRepository: "https://github.com/owner/repo", AnnotationCommit: "commit-1",
				},
				CreationTimestamp: metav1.NewTime(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)),
			},
			Data: map[string]string{DataVersion: "v1"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "snap-v2", Namespace: namespace,
				Labels: map[string]string{LabelKind: KindSnapshot, LabelWorkspace: "ws-1", LabelVersion: "v2"},
				Annotations: map[string]string{
					AnnotationRepository: "https://github.com/owner/repo", AnnotationCommit: "commit-2",
				},
				CreationTimestamp: metav1.NewTime(time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)),
			},
			Data: map[string]string{DataVersion: "v2"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "other-snapshot", Namespace: namespace,
				Labels: map[string]string{LabelKind: KindSnapshot, LabelWorkspace: "ws-2", LabelVersion: "v9"},
			},
			Data: map[string]string{DataVersion: "v9"},
		},
	}
	for _, object := range objects {
		if _, err := client.CoreV1().ConfigMaps(namespace).Create(ctx, object, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create ConfigMap %s: %v", object.Name, err)
		}
	}
	reader := Reader{Client: client, Namespace: namespace}
	versions, err := reader.ListVersions(ctx, "ws-1")
	if err != nil {
		t.Fatalf("ListVersions() error: %v", err)
	}
	if len(versions) != 2 || versions[0].Version != "v2" || !versions[0].Current ||
		versions[0].Provenance.Commit != "commit-2" || versions[1].Version != "v1" || versions[1].Current {
		t.Fatalf("ListVersions() = %+v", versions)
	}
	if _, err := reader.ListVersions(ctx, "missing"); err == nil {
		t.Fatal("ListVersions() without a pointer succeeded")
	}
}
