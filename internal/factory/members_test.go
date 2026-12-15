package factory

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func membersTree(t *testing.T, members string) Tree {
	t.Helper()
	files := baseFiles()
	if members != "" {
		files["ws/members.yaml"] = members
	}
	root := writeTree(t, files)
	tree, err := Load(root, LoadOptions{})
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	return tree
}

func TestMembersFileValidatesAndMovesTheDigest(t *testing.T) {
	plain := membersTree(t, "")
	withMembers := membersTree(t, "members:\n  - id: alice\n    display_name: Alice\n    github_logins: [alice, Alice-Old]\n")
	edited := membersTree(t, "members:\n  - id: alice\n    display_name: Alice B\n    github_logins: [alice]\n")

	plainSnapshot, err := BuildSnapshot(plain.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot(plain): %v", err)
	}
	if plainSnapshot.Members != nil {
		t.Fatalf("plain snapshot members = %+v, want nil", plainSnapshot.Members)
	}
	memberSnapshot, err := BuildSnapshot(withMembers.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot(members): %v", err)
	}
	if memberSnapshot.Members == nil || len(memberSnapshot.Members.Members) != 1 {
		t.Fatalf("snapshot members = %+v, want alice", memberSnapshot.Members)
	}
	if memberSnapshot.Version == plainSnapshot.Version {
		t.Fatal("adding members.yaml did not change the snapshot digest")
	}
	if id, ok := memberSnapshot.Members.MemberID("ALICE-OLD"); !ok || id != "alice" {
		t.Fatalf("MemberID(ALICE-OLD) = %q, %v, want alice", id, ok)
	}
	editedSnapshot, err := BuildSnapshot(edited.Workspaces[0])
	if err != nil {
		t.Fatalf("BuildSnapshot(edited): %v", err)
	}
	if editedSnapshot.Version == memberSnapshot.Version {
		t.Fatal("editing members.yaml did not change the snapshot digest")
	}
}

func TestMembersFileRejectsDuplicateIDsAndLogins(t *testing.T) {
	for _, tt := range []struct {
		name  string
		yaml  string
		field string
	}{
		{
			name: "duplicate id",
			yaml: "members:\n  - id: alice\n    display_name: Alice\n    github_logins: [alice]\n" +
				"  - id: alice\n    display_name: Alice Two\n    github_logins: [alice2]\n",
			field: "members[1].id",
		},
		{
			name: "duplicate login ignoring case",
			yaml: "members:\n  - id: alice\n    display_name: Alice\n    github_logins: [Alice]\n" +
				"  - id: bob\n    display_name: Bob\n    github_logins: [alice]\n",
			field: "members[1].github_logins[0]",
		},
		{
			name:  "empty login",
			yaml:  "members:\n  - id: alice\n    display_name: Alice\n    github_logins: [\"\"]\n",
			field: "members[0].github_logins[0]",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := writeTree(t, func() map[string]string {
				files := baseFiles()
				files["ws/members.yaml"] = tt.yaml
				return files
			}())
			_, err := Load(root, LoadOptions{})
			if err == nil {
				t.Fatal("Load() accepted invalid members.yaml")
			}
			text := err.Error()
			if !strings.Contains(text, "ws/members.yaml") || !strings.Contains(text, tt.field) {
				t.Fatalf("error = %q, want file ws/members.yaml and field %s", text, tt.field)
			}
		})
	}
}

func TestReaderReadsMembersAndOldSnapshotsHaveNone(t *testing.T) {
	client := fake.NewSimpleClientset()
	tree := membersTree(t, "members:\n  - id: alice\n    display_name: Alice\n    github_logins: [alice]\n")
	syncer := Syncer{Client: client, Namespace: testNamespace}
	if _, err := syncer.Sync(context.Background(), tree, false); err != nil {
		t.Fatalf("Sync() unexpected error: %v", err)
	}
	reader := Reader{Client: client, Namespace: testNamespace}
	snapshot, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatalf("Current() unexpected error: %v", err)
	}
	if snapshot.Members == nil || len(snapshot.Members.Members) != 1 || snapshot.Members.Members[0].ID != "alice" {
		t.Fatalf("Current().Members = %+v, want alice", snapshot.Members)
	}

	// Simulate a snapshot written before members.yaml existed: the key is
	// absent and the reader reports no directory.
	object, err := client.CoreV1().ConfigMaps(testNamespace).Get(context.Background(), snapshot.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(snapshot): %v", err)
	}
	delete(object.Data, DataMembers)
	if _, err := client.CoreV1().ConfigMaps(testNamespace).Update(context.Background(), object, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Update(snapshot): %v", err)
	}
	old, err := reader.Current(context.Background(), "ws")
	if err != nil {
		t.Fatalf("Current(old) unexpected error: %v", err)
	}
	if old.Members != nil {
		t.Fatalf("old snapshot Members = %+v, want nil", old.Members)
	}
	if apierrors.IsNotFound(err) {
		t.Fatal("unexpected not found")
	}
}
