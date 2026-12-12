package factory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Object naming and labels. One snapshot per digest and one pointer per
// workspace make the version explicit in the object name, so a run's recorded
// version can be traced back without a second index.
const (
	ObjectPrefix   = "agento-factory-"
	LabelKind      = "agento/factory"
	LabelWorkspace = "agento/factory.workspace"

	KindPointer  = "pointer"
	KindSnapshot = "snapshot"

	DataVersion = "version"
	DataFactory = "factory"

	// AgentKeyPrefix prefixes one ConfigMap data key per agent. Kubernetes
	// forbids "/" in a ConfigMap key, so the key is agent.<name> rather than
	// the agents/<name> the outline sketched.
	AgentKeyPrefix = "agent."

	// DefaultKeep is how many snapshot versions one workspace retains. The
	// current one is never deleted.
	DefaultKeep = 5
)

// PointerName is the per-workspace ConfigMap whose data names the current
// snapshot.
func PointerName(workspace string) string {
	return ObjectPrefix + workspace
}

// Reader resolves a workspace's current snapshot from immutable ConfigMaps.
//
// The pointer and the snapshot are read on every create, so a change reaches
// the next run with no restart. A missing or malformed pair fails that create
// and names the object.
type Reader struct {
	// Client is the typed Kubernetes client. A nil client fails every read,
	// which keeps a misconfigured control plane from running without a
	// definition.
	Client kubernetes.Interface
	// Namespace holds the pointer and snapshot ConfigMaps.
	Namespace string
}

var _ Provider = Reader{}

// Current returns the snapshot the workspace's pointer names.
func (r Reader) Current(ctx context.Context, workspace string) (Snapshot, error) {
	if strings.TrimSpace(workspace) == "" {
		return Snapshot{}, fmt.Errorf("%w: workspace id is empty", ErrNotConfigured)
	}
	if r.Client == nil {
		return Snapshot{}, errors.New("factory config: no Kubernetes client configured")
	}
	configMaps := r.Client.CoreV1().ConfigMaps(r.Namespace)
	pointerName := PointerName(workspace)

	pointer, err := configMaps.Get(ctx, pointerName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return Snapshot{}, fmt.Errorf(
			"%w: ConfigMap %s/%s is missing; run factoryctl sync to publish the workspace",
			ErrNotConfigured, r.Namespace, pointerName,
		)
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("factory config: read pointer ConfigMap %s/%s: %w",
			r.Namespace, pointerName, err)
	}
	current := strings.TrimSpace(pointer.Data["current"])
	pointerVersion := strings.TrimSpace(pointer.Data[DataVersion])
	switch {
	case current == "":
		return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s has no %q key",
			ErrNotConfigured, r.Namespace, pointerName, "current")
	case pointerVersion == "":
		return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s has no %q key",
			ErrNotConfigured, r.Namespace, pointerName, DataVersion)
	}

	object, err := configMaps.Get(ctx, current, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return Snapshot{}, fmt.Errorf("%w: pointer ConfigMap %s/%s names missing snapshot %s/%s",
			ErrNotConfigured, r.Namespace, pointerName, r.Namespace, current)
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("factory config: read snapshot ConfigMap %s/%s: %w",
			r.Namespace, current, err)
	}

	version := strings.TrimSpace(object.Data[DataVersion])
	if version == "" {
		return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s has no %q key",
			ErrNotConfigured, r.Namespace, current, DataVersion)
	}
	if version != pointerVersion {
		return Snapshot{}, fmt.Errorf(
			"%w: ConfigMap %s/%s has a different version %s than pointer %s names (%s)",
			ErrNotConfigured, r.Namespace, current, version, pointerName, pointerVersion,
		)
	}

	snapshot := Snapshot{
		Workspace: workspace,
		Name:      current,
		Version:   version,
		Agents:    make(map[string]SnapshotAgent),
		Provenance: Provenance{
			Repository: object.Annotations[AnnotationRepository],
			Commit:     object.Annotations[AnnotationCommit],
		},
	}
	if raw, ok := object.Data[DataFactory]; ok && strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &snapshot.Settings); err != nil {
			return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s key %q: %v",
				ErrNotConfigured, r.Namespace, current, DataFactory, err)
		}
	}
	for key, raw := range object.Data {
		if !strings.HasPrefix(key, AgentKeyPrefix) {
			continue
		}
		name := strings.TrimPrefix(key, AgentKeyPrefix)
		var agent SnapshotAgent
		if err := json.Unmarshal([]byte(raw), &agent); err != nil {
			return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s key %q: %v",
				ErrNotConfigured, r.Namespace, current, key, err)
		}
		if agent.Name != name {
			return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s key %q holds agent %q",
				ErrNotConfigured, r.Namespace, current, key, agent.Name)
		}
		snapshot.Agents[name] = agent
	}
	if len(snapshot.Agents) == 0 {
		return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s holds no agents",
			ErrNotConfigured, r.Namespace, current)
	}
	return snapshot, nil
}

// Syncer publishes a validated tree as immutable snapshots plus one pointer per
// workspace. It is the only writer of factory objects.
type Syncer struct {
	// Client is the typed Kubernetes client. It may be nil for a dry run.
	Client kubernetes.Interface
	// Namespace holds the pointer and snapshot ConfigMaps.
	Namespace string
	// Keep is how many snapshot versions to retain. Zero uses DefaultKeep.
	Keep int
}

// PlannedObject is one ConfigMap a sync writes, or would write in a dry run.
type PlannedObject struct {
	Name    string
	Version string
}

// SyncResult reports what a sync changed, for the CLI and the control-plane
// log.
type SyncResult struct {
	Written   []PlannedObject
	Unchanged []string
	// Provenance is the checkout the published tree was read from.
	Provenance Provenance
}

// Sync writes one snapshot per workspace when its digest changed and moves the
// pointer. A workspace whose digest is unchanged writes nothing. In a dry run
// no client call is made, so the command works without a cluster.
func (s Syncer) Sync(ctx context.Context, tree Tree, dryRun bool) (SyncResult, error) {
	if s.Namespace == "" {
		return SyncResult{}, errors.New("factory sync: namespace is required")
	}
	if !dryRun && s.Client == nil {
		return SyncResult{}, errors.New("factory sync: no Kubernetes client configured")
	}

	snapshots := make([]Snapshot, 0, len(tree.Workspaces))
	for _, workspace := range tree.Workspaces {
		snapshot, err := BuildSnapshot(workspace)
		if err != nil {
			return SyncResult{}, err
		}
		snapshot.Provenance = tree.Provenance
		snapshots = append(snapshots, snapshot)
	}

	result := SyncResult{Provenance: tree.Provenance}
	for _, snapshot := range snapshots {
		if !dryRun {
			unchanged, err := s.current(ctx, snapshot)
			if err != nil {
				return result, err
			}
			if unchanged {
				// The digest did not change, so the data stays immutable. The
				// annotations can, so a snapshot published before provenance
				// existed, or by an older commit with identical content, still
				// learns where the version came from.
				if err := s.annotate(ctx, snapshot); err != nil {
					return result, err
				}
				result.Unchanged = append(result.Unchanged, snapshot.Name)
				continue
			}
		}
		if !dryRun {
			if err := s.writeSnapshot(ctx, snapshot); err != nil {
				return result, err
			}
			if err := s.movePointer(ctx, snapshot); err != nil {
				return result, err
			}
			if err := s.retain(ctx, snapshot); err != nil {
				return result, err
			}
		}
		result.Written = append(result.Written,
			PlannedObject{Name: snapshot.Name, Version: snapshot.Version},
			PlannedObject{Name: PointerName(snapshot.Workspace), Version: snapshot.Version},
		)
	}
	return result, nil
}

// current reports whether the workspace already points at this digest and the
// object is present. A dangling pointer is rewritten rather than trusted.
func (s Syncer) current(ctx context.Context, snapshot Snapshot) (bool, error) {
	configMaps := s.Client.CoreV1().ConfigMaps(s.Namespace)
	pointer, err := configMaps.Get(ctx, PointerName(snapshot.Workspace), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("factory sync: read pointer %s/%s: %w",
			s.Namespace, PointerName(snapshot.Workspace), err)
	}
	if pointer.Data[DataVersion] != snapshot.Version {
		return false, nil
	}
	if _, err := configMaps.Get(ctx, snapshot.Name, metav1.GetOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("factory sync: read snapshot %s/%s: %w", s.Namespace, snapshot.Name, err)
	}
	return true, nil
}

func (s Syncer) writeSnapshot(ctx context.Context, snapshot Snapshot) error {
	configMaps := s.Client.CoreV1().ConfigMaps(s.Namespace)
	existing, err := configMaps.Get(ctx, snapshot.Name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("factory sync: read snapshot %s/%s: %w", s.Namespace, snapshot.Name, err)
	}
	if err == nil {
		if existing.Data[DataVersion] != snapshot.Version {
			return fmt.Errorf("factory sync: ConfigMap %s/%s exists with a different version %q",
				s.Namespace, snapshot.Name, existing.Data[DataVersion])
		}
		return nil
	}

	data, err := snapshot.data()
	if err != nil {
		return err
	}
	immutable := true
	object := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapshot.Name,
			Namespace: s.Namespace,
			Labels: map[string]string{
				LabelKind:      KindSnapshot,
				LabelWorkspace: snapshot.Workspace,
			},
			Annotations: snapshot.Provenance.annotations(),
		},
		Immutable: &immutable,
		Data:      data,
	}
	if _, err := configMaps.Create(ctx, object, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("factory sync: create snapshot %s/%s: %w", s.Namespace, snapshot.Name, err)
	}
	return nil
}

func (s Syncer) movePointer(ctx context.Context, snapshot Snapshot) error {
	configMaps := s.Client.CoreV1().ConfigMaps(s.Namespace)
	name := PointerName(snapshot.Workspace)
	object := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: s.Namespace,
			Labels: map[string]string{
				LabelKind:      KindPointer,
				LabelWorkspace: snapshot.Workspace,
			},
			Annotations: snapshot.Provenance.annotations(),
		},
		Data: map[string]string{
			"current":   snapshot.Name,
			DataVersion: snapshot.Version,
		},
	}
	_, err := configMaps.Create(ctx, object, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		existing, getErr := configMaps.Get(ctx, name, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("factory sync: read pointer %s/%s: %w", s.Namespace, name, getErr)
		}
		existing.Data = object.Data
		existing.Labels = object.Labels
		existing.Annotations = object.Annotations
		_, err = configMaps.Update(ctx, existing, metav1.UpdateOptions{})
	}
	if err != nil {
		return fmt.Errorf("factory sync: write pointer %s/%s: %w", s.Namespace, name, err)
	}
	return nil
}

// annotate records provenance on the snapshot and the pointer without touching
// the versioned data. An immutable ConfigMap may not change data, but its
// metadata may, so a previously published version can gain provenance. An
// empty provenance writes nothing: an untracked tree does not erase an older
// commit it cannot verify.
func (s Syncer) annotate(ctx context.Context, snapshot Snapshot) error {
	annotations := snapshot.Provenance.annotations()
	if len(annotations) == 0 {
		return nil
	}
	configMaps := s.Client.CoreV1().ConfigMaps(s.Namespace)
	for _, name := range []string{snapshot.Name, PointerName(snapshot.Workspace)} {
		object, err := configMaps.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("factory sync: read %s/%s to record provenance: %w", s.Namespace, name, err)
		}
		if object.Annotations[AnnotationRepository] == annotations[AnnotationRepository] &&
			object.Annotations[AnnotationCommit] == annotations[AnnotationCommit] {
			continue
		}
		if object.Annotations == nil {
			object.Annotations = map[string]string{}
		}
		for key, value := range annotations {
			object.Annotations[key] = value
		}
		if _, err := configMaps.Update(ctx, object, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("factory sync: record provenance on %s/%s: %w", s.Namespace, name, err)
		}
	}
	return nil
}

// retain keeps the newest Keep snapshots and never deletes the current one.
func (s Syncer) retain(ctx context.Context, snapshot Snapshot) error {
	keep := s.Keep
	if keep <= 0 {
		keep = DefaultKeep
	}
	list, err := s.Client.CoreV1().ConfigMaps(s.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("factory sync: list snapshots for %s: %w", snapshot.Workspace, err)
	}
	var remaining []corev1.ConfigMap
	for _, object := range list.Items {
		if object.Labels[LabelKind] != KindSnapshot || object.Labels[LabelWorkspace] != snapshot.Workspace {
			continue
		}
		remaining = append(remaining, object)
	}
	sort.Slice(remaining, func(i, j int) bool {
		left, right := remaining[i].CreationTimestamp, remaining[j].CreationTimestamp
		if left.Equal(&right) {
			return remaining[i].Name < remaining[j].Name
		}
		return left.Before(&right)
	})
	for len(remaining) > keep {
		index := -1
		for i, object := range remaining {
			if object.Name != snapshot.Name {
				index = i
				break
			}
		}
		if index < 0 {
			break
		}
		victim := remaining[index]
		if err := s.Client.CoreV1().ConfigMaps(s.Namespace).Delete(ctx, victim.Name, metav1.DeleteOptions{}); err != nil {
			return fmt.Errorf("factory sync: delete old snapshot %s/%s: %w", s.Namespace, victim.Name, err)
		}
		remaining = append(remaining[:index], remaining[index+1:]...)
	}
	return nil
}
