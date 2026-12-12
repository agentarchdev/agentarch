package factory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const testNamespace = "control-plane"

func loadedTree(t *testing.T) Tree {
	t.Helper()
	root := writeTree(t, baseFiles())
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	return tree
}

func withInstructions(tree Tree, instructions string) Tree {
	tree.Workspaces[0].Agents[0].Instructions = instructions
	return tree
}

func snapshotObjects(t *testing.T, client *fake.Clientset) []corev1.ConfigMap {
	t.Helper()
	list, err := client.CoreV1().ConfigMaps(testNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("List() unexpected error: %v", err)
	}
	var snapshots []corev1.ConfigMap
	for _, object := range list.Items {
		if object.Labels[LabelKind] == KindSnapshot {
			snapshots = append(snapshots, object)
		}
	}
	return snapshots
}

func TestSyncWritesSnapshotAndPointer(t *testing.T) {
	client := fake.NewSimpleClientset()
	tree := loadedTree(t)
	syncer := Syncer{Client: client, Namespace: testNamespace}

	result, err := syncer.Sync(context.Background(), tree, false)
	if err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}
	if len(result.Written) != 2 || len(result.Unchanged) != 0 {
		t.Fatalf("result = %+v, want one snapshot and one pointer written", result)
	}

	snapshot, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	object, err := client.CoreV1().ConfigMaps(testNamespace).Get(context.Background(), snapshot.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(snapshot) unexpected error: %v", err)
	}
	if object.Immutable == nil || !*object.Immutable {
		t.Fatal("snapshot is not immutable")
	}
	if object.Data[DataVersion] != snapshot.Version {
		t.Fatalf("snapshot version = %q, want %q", object.Data[DataVersion], snapshot.Version)
	}
	var agent SnapshotAgent
	if err := json.Unmarshal([]byte(object.Data[AgentKeyPrefix+"coder"]), &agent); err != nil {
		t.Fatalf("snapshot agent is not JSON: %v", err)
	}
	if agent.Name != "coder" || agent.Image != "busybox:1.36" ||
		!strings.Contains(agent.Instructions, "agento-run-ok") {
		t.Fatalf("snapshot agent = %+v, want the resolved definition", agent)
	}

	pointer, err := client.CoreV1().ConfigMaps(testNamespace).Get(context.Background(), PointerName("ws"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(pointer) unexpected error: %v", err)
	}
	if pointer.Data["current"] != snapshot.Name || pointer.Data[DataVersion] != snapshot.Version {
		t.Fatalf("pointer data = %+v, want current=%s version=%s", pointer.Data, snapshot.Name, snapshot.Version)
	}
}

func TestSyncUnchangedWritesNothing(t *testing.T) {
	client := fake.NewSimpleClientset()
	tree := loadedTree(t)
	syncer := Syncer{Client: client, Namespace: testNamespace}

	if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
		t.Fatalf("first Sync() unexpected error: %v", err)
	}
	result, err := syncer.Sync(context.Background(), tree, false)
	if err != nil {
		t.Fatalf("second Sync() unexpected error: %v", err)
	}
	if len(result.Written) != 0 || len(result.Unchanged) != 1 {
		t.Fatalf("second result = %+v, want one unchanged workspace and no writes", result)
	}
	list, _ := client.CoreV1().ConfigMaps(testNamespace).List(context.Background(), metav1.ListOptions{})
	if len(list.Items) != 2 {
		t.Fatalf("ConfigMaps = %d, want one snapshot and one pointer", len(list.Items))
	}
}

func TestSyncNewDigestWritesNewSnapshotAndMovesPointer(t *testing.T) {
	client := fake.NewSimpleClientset()
	syncer := Syncer{Client: client, Namespace: testNamespace}
	first := loadedTree(t)
	firstSnapshot, _ := BuildSnapshot(first.Workspaces[0])
	if _, err := syncer.Sync(context.Background(), first, false); err != nil {
		t.Fatalf("first Sync() unexpected error: %v", err)
	}

	second := withInstructions(first, "Reply with exactly: agento-run-v2\n")
	result, err := syncer.Sync(context.Background(), second, false)
	if err != nil {
		t.Fatalf("second Sync() unexpected error: %v", err)
	}
	if len(result.Written) != 2 {
		t.Fatalf("second result = %+v, want a new snapshot and a pointer move", result)
	}
	secondSnapshot, _ := BuildSnapshot(second.Workspaces[0])
	if secondSnapshot.Version == firstSnapshot.Version {
		t.Fatal("instructions changed but the digest did not")
	}
	pointer, _ := client.CoreV1().ConfigMaps(testNamespace).Get(context.Background(), PointerName("ws"), metav1.GetOptions{})
	if pointer.Data["current"] != secondSnapshot.Name || pointer.Data[DataVersion] != secondSnapshot.Version {
		t.Fatalf("pointer = %+v, want the second snapshot", pointer.Data)
	}
	if _, err := client.CoreV1().ConfigMaps(testNamespace).Get(context.Background(), firstSnapshot.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("the first snapshot was removed: %v", err)
	}
	if got := len(snapshotObjects(t, client)); got != 2 {
		t.Fatalf("snapshots = %d, want 2", got)
	}
}

func TestWatcherInvalidTreeLeavesPointerUntouched(t *testing.T) {
	client := fake.NewSimpleClientset()
	syncer := Syncer{Client: client, Namespace: testNamespace}
	root := writeTree(t, baseFiles())
	if _, err := syncer.Sync(context.Background(), loadedTree(t), false); err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}
	before, _ := client.CoreV1().ConfigMaps(testNamespace).Get(context.Background(), PointerName("ws"), metav1.GetOptions{})
	snapshotsBefore := len(snapshotObjects(t, client))

	broken := filepath.Join(root, "ws", "agents", "coder.yaml")
	if err := os.WriteFile(broken, []byte(validAgent+"extra: true\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", broken, err)
	}
	watcher := Watcher{SourceDir: root, Syncer: syncer, Workspaces: []string{"ws"}}
	if _, err := watcher.SyncOnce(context.Background()); err == nil {
		t.Fatal("SyncOnce() succeeded on an invalid tree")
	}
	after, _ := client.CoreV1().ConfigMaps(testNamespace).Get(context.Background(), PointerName("ws"), metav1.GetOptions{})
	if after.Data["current"] != before.Data["current"] || after.Data[DataVersion] != before.Data[DataVersion] {
		t.Fatalf("pointer moved after an invalid tree: before %+v after %+v", before.Data, after.Data)
	}
	if got := len(snapshotObjects(t, client)); got != snapshotsBefore {
		t.Fatalf("snapshots = %d after an invalid tree, want %d", got, snapshotsBefore)
	}
}

func TestWatcherEmptyAllowListPublishesNothing(t *testing.T) {
	client := fake.NewSimpleClientset()
	syncer := Syncer{Client: client, Namespace: testNamespace}
	root := writeTree(t, baseFiles())

	watcher := Watcher{SourceDir: root, Syncer: syncer}
	result, err := watcher.SyncOnce(context.Background())
	if err != nil {
		t.Fatalf("SyncOnce() unexpected error: %v", err)
	}
	if len(result.Written) != 0 || len(result.Unchanged) != 0 {
		t.Fatalf("SyncOnce() with no allow-list wrote %+v, want nothing", result)
	}
	list, err := client.CoreV1().ConfigMaps(testNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("List() unexpected error: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("published %d ConfigMaps without an allow-list, want 0", len(list.Items))
	}
}

func TestSyncRetainsFiveAndNeverDeletesCurrent(t *testing.T) {
	client := fake.NewSimpleClientset()
	created := 0
	client.PrependReactor("create", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		object, ok := action.(k8stesting.CreateAction).GetObject().(*corev1.ConfigMap)
		if !ok {
			return false, nil, nil
		}
		created++
		object.CreationTimestamp = metav1.NewTime(time.Unix(int64(created), 0))
		return false, nil, nil
	})
	syncer := Syncer{Client: client, Namespace: testNamespace, Keep: 5}
	tree := loadedTree(t)
	for version := 0; version < 7; version++ {
		tree = withInstructions(tree, "Reply with version "+string(rune('a'+version))+"\n")
		if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
			t.Fatalf("Sync(version %d) unexpected error: %v", version, err)
		}
	}
	snapshots := snapshotObjects(t, client)
	if len(snapshots) != 5 {
		t.Fatalf("snapshots = %d, want 5", len(snapshots))
	}
	current, _ := BuildSnapshot(tree.Workspaces[0])
	found := false
	for _, object := range snapshots {
		if object.Name == current.Name {
			found = true
		}
	}
	if !found {
		t.Fatalf("retention deleted the current snapshot %s", current.Name)
	}
}

func TestReaderCurrent(t *testing.T) {
	client := fake.NewSimpleClientset()
	tree := loadedTree(t)
	syncer := Syncer{Client: client, Namespace: testNamespace}
	if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}

	reader := Reader{Client: client, Namespace: testNamespace}
	snapshot, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatalf("Current() unexpected error: %v", err)
	}
	want, _ := BuildSnapshot(tree.Workspaces[0])
	if snapshot.Version != want.Version || snapshot.Name != want.Name || snapshot.Workspace != "ws" {
		t.Fatalf("snapshot = %+v, want version %s name %s", snapshot, want.Version, want.Name)
	}
	agent, ok := snapshot.Agent("coder")
	if !ok {
		t.Fatal("snapshot has no coder agent")
	}
	if agent.Model != "deepseek-chat" || agent.Image != "busybox:1.36" ||
		len(agent.Skills) != 1 || len(agent.Env) != 1 {
		t.Fatalf("agent = %+v, want the resolved definition", agent)
	}
}

func TestReaderMissingPointerNamesTheObject(t *testing.T) {
	reader := Reader{Client: fake.NewSimpleClientset(), Namespace: testNamespace}
	_, err := reader.Current(context.Background(), "ws-missing")
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Current() error = %v, want ErrNotConfigured", err)
	}
	if !strings.Contains(err.Error(), "agento-factory-ws-missing") {
		t.Fatalf("error does not name the pointer: %v", err)
	}
}

func TestReaderMalformedSnapshot(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.CoreV1().ConfigMaps(testNamespace).Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: PointerName("ws"), Namespace: testNamespace},
		Data:       map[string]string{"current": "agento-factory-ws-abc123", DataVersion: "abc123"},
	}, metav1.CreateOptions{})
	client.CoreV1().ConfigMaps(testNamespace).Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "agento-factory-ws-abc123", Namespace: testNamespace},
		Data: map[string]string{
			DataVersion:          "abc123",
			AgentKeyPrefix + "x": "{not json",
		},
	}, metav1.CreateOptions{})

	reader := Reader{Client: client, Namespace: testNamespace}
	_, err := reader.Current(context.Background(), "ws")
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Current() error = %v, want ErrNotConfigured", err)
	}
	if !strings.Contains(err.Error(), `key "agent.x"`) {
		t.Fatalf("error does not name the key: %v", err)
	}
}

func TestReaderVersionMismatch(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.CoreV1().ConfigMaps(testNamespace).Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: PointerName("ws"), Namespace: testNamespace},
		Data:       map[string]string{"current": "agento-factory-ws-abc123", DataVersion: "abc123"},
	}, metav1.CreateOptions{})
	client.CoreV1().ConfigMaps(testNamespace).Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "agento-factory-ws-abc123", Namespace: testNamespace},
		Data:       map[string]string{DataVersion: "other", AgentKeyPrefix + "x": `{"name":"x","instructions":"hi","image":"img","model":"m","runtime":"r"}`},
	}, metav1.CreateOptions{})

	reader := Reader{Client: client, Namespace: testNamespace}
	_, err := reader.Current(context.Background(), "ws")
	if !errors.Is(err, ErrNotConfigured) || !strings.Contains(err.Error(), "different version") {
		t.Fatalf("Current() error = %v, want a version mismatch", err)
	}
}

func TestCommentsDoNotChangeTheVersion(t *testing.T) {
	root := writeTree(t, baseFiles())
	first, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	firstSnapshot, _ := BuildSnapshot(first.Workspaces[0])

	path := filepath.Join(root, "ws", "agents", "coder.yaml")
	commented := "# a comment that changes no value\n" + validAgent
	if err := os.WriteFile(path, []byte(commented), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
	second, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	secondSnapshot, _ := BuildSnapshot(second.Workspaces[0])
	if firstSnapshot.Version != secondSnapshot.Version {
		t.Fatalf("comment-only change changed the version: %s -> %s",
			firstSnapshot.Version, secondSnapshot.Version)
	}

	changed := withInstructions(second, "Reply with something else\n")
	changedSnapshot, _ := BuildSnapshot(changed.Workspaces[0])
	if changedSnapshot.Version == secondSnapshot.Version {
		t.Fatal("an instructions change did not change the version")
	}
}
