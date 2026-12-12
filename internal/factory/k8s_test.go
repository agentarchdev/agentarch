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

func skillsObjects(t *testing.T, client *fake.Clientset) []corev1.ConfigMap {
	t.Helper()
	list, err := client.CoreV1().ConfigMaps(testNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("List() unexpected error: %v", err)
	}
	var skills []corev1.ConfigMap
	for _, object := range list.Items {
		if object.Labels[LabelKind] == KindSkills {
			skills = append(skills, object)
		}
	}
	return skills
}

// skillsTree is one workspace whose agent uses a workspace-provided skill, so
// every sync also writes the skills ConfigMap.
func skillsTree(t *testing.T, content string) Tree {
	t.Helper()
	root := writeTree(t, workspaceFiles(map[string]string{
		"ws/agents/coder.yaml":             agentWithSkills("go-testing-ws"),
		"ws/skills/go-testing-ws/SKILL.md": content,
	}))
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	return tree
}

// A sha256 digest is 64 characters; a Kubernetes label value allows 63. The
// version label must be truncated or the API server rejects the object.
func TestVersionLabelFitsKubernetesLimit(t *testing.T) {
	long := strings.Repeat("a", 64)
	if got := labelVersion(long); len(got) != 63 || got != long[:63] {
		t.Fatalf("labelVersion() = %q, want the 63-character prefix", got)
	}
	if got := labelVersion("short"); got != "short" {
		t.Fatalf("labelVersion(short) = %q, want it unchanged", got)
	}
}

func TestSyncWritesSkillsConfigMapAndPointerNamesIt(t *testing.T) {
	client := fake.NewSimpleClientset()
	tree := skillsTree(t, "Run the workspace's tests.\n")
	syncer := Syncer{Client: client, Namespace: testNamespace}

	result, err := syncer.Sync(context.Background(), tree, false)
	if err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}
	if len(result.Written) != 3 {
		t.Fatalf("result = %+v, want a snapshot, a skills ConfigMap and a pointer", result)
	}

	snapshot, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	if snapshot.SkillsConfigMap == "" {
		t.Fatal("snapshot has no skills ConfigMap name")
	}
	skills, err := client.CoreV1().ConfigMaps(testNamespace).Get(
		context.Background(), snapshot.SkillsConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(skills) unexpected error: %v", err)
	}
	if skills.Immutable == nil || !*skills.Immutable {
		t.Fatal("skills ConfigMap is not immutable")
	}
	if skills.Labels[LabelVersion] != labelVersion(snapshot.Version) {
		t.Fatalf("skills version label = %q, want %q", skills.Labels[LabelVersion], snapshot.Version)
	}
	if _, ok := skills.Data["index.json"]; !ok {
		t.Fatalf("skills data = %v, want an index.json manifest", skills.Data)
	}
	if !strings.Contains(skills.Data["index.json"], `"SKILL.md":"f0"`) {
		t.Fatalf("index.json = %q, want the file mapped to a key", skills.Data["index.json"])
	}
	if skills.Data["f0"] != "Run the workspace's tests.\n" {
		t.Fatalf("file content = %q, want the skill text", skills.Data["f0"])
	}

	pointer, err := client.CoreV1().ConfigMaps(testNamespace).Get(
		context.Background(), PointerName("ws"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(pointer) unexpected error: %v", err)
	}
	if pointer.Data[DataSkills] != snapshot.SkillsConfigMap {
		t.Fatalf("pointer skills = %q, want %q", pointer.Data[DataSkills], snapshot.SkillsConfigMap)
	}

	reader := Reader{Client: client, Namespace: testNamespace}
	current, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatalf("Current() unexpected error: %v", err)
	}
	if current.SkillsConfigMap != snapshot.SkillsConfigMap {
		t.Fatalf("read skills ConfigMap = %q, want %q", current.SkillsConfigMap, snapshot.SkillsConfigMap)
	}
	if current.SkillDigests["go-testing-ws"] != snapshot.SkillDigests["go-testing-ws"] {
		t.Fatalf("read skill digests = %v, want %v", current.SkillDigests, snapshot.SkillDigests)
	}
}

func TestRetentionKeepsSkillsWithTheirSnapshot(t *testing.T) {
	client := fake.NewSimpleClientset()
	syncer := Syncer{Client: client, Namespace: testNamespace, Keep: 1}
	first := skillsTree(t, "first version\n")
	if _, err := syncer.Sync(context.Background(), first, false); err != nil {
		t.Fatalf("first Sync() unexpected error: %v", err)
	}
	second := skillsTree(t, "second version\n")
	if _, err := syncer.Sync(context.Background(), second, false); err != nil {
		t.Fatalf("second Sync() unexpected error: %v", err)
	}

	snapshots := snapshotObjects(t, client)
	if len(snapshots) != 1 {
		t.Fatalf("snapshots = %d, want 1", len(snapshots))
	}
	skills := skillsObjects(t, client)
	if len(skills) != 1 {
		t.Fatalf("skills ConfigMaps = %d, want 1 retained with its snapshot", len(skills))
	}
	current, _ := BuildSnapshot(second.Workspaces[0])
	if snapshots[0].Name != current.Name {
		t.Fatalf("retained snapshot = %q, want the current %q", snapshots[0].Name, current.Name)
	}
	if skills[0].Name != current.SkillsConfigMap {
		t.Fatalf("retained skills = %q, want the current %q", skills[0].Name, current.SkillsConfigMap)
	}
}

// A version whose skills ConfigMap disappeared is incomplete: the next sync
// rewrites it rather than trusting the pointer.
func TestSyncRestoresAMissingSkillsConfigMap(t *testing.T) {
	client := fake.NewSimpleClientset()
	tree := skillsTree(t, "content\n")
	syncer := Syncer{Client: client, Namespace: testNamespace}
	if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
		t.Fatalf("first Sync() unexpected error: %v", err)
	}
	snapshot, _ := BuildSnapshot(tree.Workspaces[0])
	if err := client.CoreV1().ConfigMaps(testNamespace).Delete(
		context.Background(), snapshot.SkillsConfigMap, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("Delete() unexpected error: %v", err)
	}

	result, err := syncer.Sync(context.Background(), tree, false)
	if err != nil {
		t.Fatalf("second Sync() unexpected error: %v", err)
	}
	if len(result.Written) == 0 {
		t.Fatal("second Sync() wrote nothing, want the skills ConfigMap restored")
	}
	if _, err := client.CoreV1().ConfigMaps(testNamespace).Get(
		context.Background(), snapshot.SkillsConfigMap, metav1.GetOptions{}); err != nil {
		t.Fatalf("skills ConfigMap was not restored: %v", err)
	}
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
	if agent.Name != "coder" || agent.Image != catalogImage ||
		!strings.Contains(agent.Instructions, "agentarch-run-ok") {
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

	second := withInstructions(first, "Reply with exactly: agentarch-run-v2\n")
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
	if agent.Model != "deepseek-chat" || agent.Image != catalogImage ||
		len(agent.Skills) != 1 || len(agent.Env) != 1 {
		t.Fatalf("agent = %+v, want the resolved definition", agent)
	}
}

// A snapshot whose skills ConfigMap disappeared cannot be mounted. Create
// reports the missing object before a key is minted, instead of letting the
// pod fail to start.
func TestReaderCurrentFailsWhenSkillsConfigMapIsMissing(t *testing.T) {
	client := fake.NewSimpleClientset()
	tree := skillsTree(t, "content\n")
	syncer := Syncer{Client: client, Namespace: testNamespace}
	if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}
	snapshot, _ := BuildSnapshot(tree.Workspaces[0])
	if err := client.CoreV1().ConfigMaps(testNamespace).Delete(
		context.Background(), snapshot.SkillsConfigMap, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("Delete() unexpected error: %v", err)
	}

	reader := Reader{Client: client, Namespace: testNamespace}
	_, err := reader.Current(context.Background(), "ws")
	var missing *PreflightError
	if !errors.As(err, &missing) {
		t.Fatalf("Current() error = %v, want a PreflightError", err)
	}
	if !strings.Contains(err.Error(), snapshot.SkillsConfigMap) {
		t.Fatalf("error = %v, want the ConfigMap named", err)
	}
}

// Each credential slot resolves to the platform-owned Secret. A missing one
// is a create-time refusal naming the Secret, not a pod that never starts.
func TestReaderCurrentChecksMCPCredentialSecrets(t *testing.T) {
	root := writeTree(t, workspaceFiles(map[string]string{"ws/mcp.yaml": validMCP}))
	tree, err := Load(root, LoadOptions{MCPHosts: []string{"mcp.acme.internal"}})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	client := fake.NewSimpleClientset()
	syncer := Syncer{Client: client, Namespace: testNamespace}
	if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}

	reader := Reader{Client: client, Namespace: testNamespace}
	_, err = reader.Current(context.Background(), "ws")
	var missing *PreflightError
	if !errors.As(err, &missing) {
		t.Fatalf("Current() error = %v, want a PreflightError", err)
	}
	for _, want := range []string{`mcp server "github"`, "agentarch-mcp-ws-github"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want %q", err, want)
		}
	}

	if _, err := client.CoreV1().Secrets(testNamespace).Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "agentarch-mcp-ws-github", Namespace: testNamespace},
		Data:       map[string][]byte{"token": []byte("s3cret")},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Create(secret) unexpected error: %v", err)
	}
	snapshot, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatalf("Current() with the credential Secret: %v", err)
	}
	if snapshot.MCPServers["github"].Credential != "github" {
		t.Fatalf("snapshot servers = %+v, want the declared slot", snapshot.MCPServers)
	}
}

func TestReaderMissingPointerNamesTheObject(t *testing.T) {
	reader := Reader{Client: fake.NewSimpleClientset(), Namespace: testNamespace}
	_, err := reader.Current(context.Background(), "ws-missing")
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Current() error = %v, want ErrNotConfigured", err)
	}
	if !strings.Contains(err.Error(), "agentarch-factory-ws-missing") {
		t.Fatalf("error does not name the pointer: %v", err)
	}
}

func TestReaderMalformedSnapshot(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.CoreV1().ConfigMaps(testNamespace).Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: PointerName("ws"), Namespace: testNamespace},
		Data:       map[string]string{"current": "agentarch-factory-ws-abc123", DataVersion: "abc123"},
	}, metav1.CreateOptions{})
	client.CoreV1().ConfigMaps(testNamespace).Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "agentarch-factory-ws-abc123", Namespace: testNamespace},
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
		Data:       map[string]string{"current": "agentarch-factory-ws-abc123", DataVersion: "abc123"},
	}, metav1.CreateOptions{})
	client.CoreV1().ConfigMaps(testNamespace).Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "agentarch-factory-ws-abc123", Namespace: testNamespace},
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
