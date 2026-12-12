package factory

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

const (
	testCommitA = "1111111111111111111111111111111111111111"
	testCommitB = "2222222222222222222222222222222222222222"
	testRemote  = "https://github.com/acme/company-agentarch-config-repo.git"
)

// writeFiles writes a file map under root, creating parents. It is the
// provenance fixtures' counterpart to writeTree, which owns its root.
func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", path, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", path, err)
		}
	}
}

// gitSyncCheckout reproduces the layout registry.k8s.io/git-sync/git-sync:v4.4.0
// leaves with --root=<root> --link=source: a bare-ish repository holding
// .git/config/worktrees/<commit> and a source symlink to .worktrees/<commit>.
// The fixture is a copy of the observed shape, not a guess.
func gitSyncCheckout(t *testing.T, commit, remote string) string {
	t.Helper()
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".git/config":                                    "[core]\n\tbare = false\n[remote \"origin\"]\n\turl = " + remote + "\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n",
		".git/worktrees/" + commit + "/HEAD":             commit + "\n",
		".git/worktrees/" + commit + "/commondir":        "../..\n",
		".worktrees/" + commit + "/.git":                 "gitdir: ../../.git/worktrees/" + commit + "\n",
		".worktrees/" + commit + "/catalog.yaml":         validCatalog,
		".worktrees/" + commit + "/ws/factory.yaml":      validSettings,
		".worktrees/" + commit + "/ws/agents/coder.yaml": validAgent,
	})
	if err := os.Symlink(filepath.Join(".worktrees", commit), filepath.Join(root, "source")); err != nil {
		t.Fatalf("Symlink(source): %v", err)
	}
	return filepath.Join(root, "source")
}

func TestLoadReadsProvenanceFromGitSyncCheckout(t *testing.T) {
	tree, err := Load(gitSyncCheckout(t, testCommitA, testRemote), LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if tree.Provenance.Repository != testRemote || tree.Provenance.Commit != testCommitA {
		t.Fatalf("provenance = %+v, want %s@%s", tree.Provenance, testRemote, testCommitA)
	}
	if tree.Provenance.String() != testRemote+"@"+testCommitA {
		t.Fatalf("String() = %q, want repository@commit", tree.Provenance.String())
	}
}

func TestLoadReadsProvenanceFromPlainCheckout(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".git/config":          "[remote \"origin\"]\n\turl = https://token:secret@github.com/acme/config.git\n",
		".git/HEAD":            "ref: refs/heads/main\n",
		".git/refs/heads/main": testCommitB + "\n",
		"catalog.yaml":         validCatalog,
		"ws/factory.yaml":      validSettings,
		"ws/agents/coder.yaml": validAgent,
	})
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if tree.Provenance.Commit != testCommitB {
		t.Fatalf("commit = %q, want %q", tree.Provenance.Commit, testCommitB)
	}
	if tree.Provenance.Repository != "https://github.com/acme/config.git" {
		t.Fatalf("repository = %q, want credentials stripped", tree.Provenance.Repository)
	}
}

func TestLoadReadsPackedRef(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".git/config":          "[remote \"origin\"]\n\turl = " + testRemote + "\n",
		".git/HEAD":            "ref: refs/heads/main\n",
		".git/packed-refs":     "# pack-refs with: peeled fully-peeled sorted\n" + testCommitA + " refs/heads/main\n",
		"catalog.yaml":         validCatalog,
		"ws/factory.yaml":      validSettings,
		"ws/agents/coder.yaml": validAgent,
	})
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if tree.Provenance.Commit != testCommitA {
		t.Fatalf("commit = %q, want %q", tree.Provenance.Commit, testCommitA)
	}
}

func TestLoadWithoutCheckoutHasNoProvenance(t *testing.T) {
	root := writeTree(t, baseFiles())
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if tree.Provenance.Known() {
		t.Fatalf("provenance = %+v, want none for an untracked tree", tree.Provenance)
	}
}

func TestProvenanceDoesNotChangeVersion(t *testing.T) {
	first, err := Load(gitSyncCheckout(t, testCommitA, testRemote), LoadOptions{})
	if err != nil {
		t.Fatalf("Load(A) unexpected error: %v", err)
	}
	second, err := Load(gitSyncCheckout(t, testCommitB, testRemote), LoadOptions{})
	if err != nil {
		t.Fatalf("Load(B) unexpected error: %v", err)
	}
	left, err := BuildSnapshot(first.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot(A) unexpected error: %v", err)
	}
	right, err := BuildSnapshot(second.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot(B) unexpected error: %v", err)
	}
	if left.Version != right.Version || left.Name != right.Name {
		t.Fatalf("versions differ by commit: %s/%s vs %s/%s",
			left.Name, left.Version, right.Name, right.Version)
	}
}

func TestSyncRecordsProvenanceOnSnapshotAndPointer(t *testing.T) {
	tree, err := Load(gitSyncCheckout(t, testCommitA, testRemote), LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	client := fake.NewSimpleClientset()
	syncer := Syncer{Client: client, Namespace: testNamespace}

	result, err := syncer.Sync(context.Background(), tree, false)
	if err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}
	if result.Provenance.Commit != testCommitA {
		t.Fatalf("result provenance = %+v, want commit %s", result.Provenance, testCommitA)
	}

	snapshot, err := BuildSnapshot(tree.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot() unexpected error: %v", err)
	}
	for _, name := range []string{snapshot.Name, PointerName("ws")} {
		object, err := client.CoreV1().ConfigMaps(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Get(%s) unexpected error: %v", name, err)
		}
		if got := object.Annotations[AnnotationRepository]; got != testRemote {
			t.Fatalf("%s repository annotation = %q, want %q", name, got, testRemote)
		}
		if got := object.Annotations[AnnotationCommit]; got != testCommitA {
			t.Fatalf("%s commit annotation = %q, want %q", name, got, testCommitA)
		}
	}

	// Same content at a later commit is still one version, but the recorded
	// source follows the checkout. The data does not change.
	tree.Provenance.Commit = testCommitB
	result, err = syncer.Sync(context.Background(), tree, false)
	if err != nil {
		t.Fatalf("second Sync() unexpected error: %v", err)
	}
	if len(result.Written) != 0 || len(result.Unchanged) != 1 {
		t.Fatalf("second result = %+v, want one unchanged workspace", result)
	}
	object, err := client.CoreV1().ConfigMaps(testNamespace).Get(context.Background(), snapshot.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(snapshot) unexpected error: %v", err)
	}
	if got := object.Annotations[AnnotationCommit]; got != testCommitB {
		t.Fatalf("snapshot commit annotation = %q, want %q", got, testCommitB)
	}
	if object.Data[DataVersion] != snapshot.Version {
		t.Fatalf("snapshot version = %q, want unchanged %q", object.Data[DataVersion], snapshot.Version)
	}
}

func TestReaderReturnsRecordedProvenance(t *testing.T) {
	tree, err := Load(gitSyncCheckout(t, testCommitA, testRemote), LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	client := fake.NewSimpleClientset()
	syncer := Syncer{Client: client, Namespace: testNamespace}
	if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}
	reader := Reader{Client: client, Namespace: testNamespace}
	snapshot, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatalf("Current() unexpected error: %v", err)
	}
	if snapshot.Provenance.Repository != testRemote || snapshot.Provenance.Commit != testCommitA {
		t.Fatalf("read provenance = %+v, want %s@%s", snapshot.Provenance, testRemote, testCommitA)
	}
}
