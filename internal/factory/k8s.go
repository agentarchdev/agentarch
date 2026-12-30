package factory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/agentarchdev/agentarch/internal/mcpconfig"
)

// Object naming and labels. One snapshot per digest and one pointer per
// workspace make the version explicit in the object name, so a run's recorded
// version can be traced back without a second index.
const (
	ObjectPrefix   = "agentarch-factory-"
	LabelKind      = "agentarch/factory"
	LabelWorkspace = "agentarch/factory.workspace"
	LabelVersion   = "agentarch/factory.version"

	KindPointer  = "pointer"
	KindSnapshot = "snapshot"
	KindSkills   = "skills"

	DataVersion = "version"
	DataFactory = "factory"
	// DataSkills names the skills ConfigMap and its content digests on the
	// snapshot, and the current ConfigMap on the pointer.
	DataSkills = "skills"
	// DataMCP carries the workspace's MCP servers on the snapshot.
	DataMCP = "mcp"
	// DataSquad carries the workspace's stage and roster policy on the
	// snapshot. A snapshot written before squads existed has no such key.
	DataSquad = "squad"
	// DataLessons carries the workspace's validated lessons on the snapshot,
	// including each lesson's file digest. A workspace without lessons has no
	// such key.
	DataLessons = "lessons"
	// DataMembers carries the workspace's optional members.yaml directory. A
	// snapshot written before members existed has no such key and reads as no
	// directory.
	DataMembers = "members"
	// DataCompute carries the workspace's optional runtime.yaml compute block.
	// A snapshot written before compute existed has no such key and reads as
	// ephemeral.
	DataCompute = "compute"
	// DataRuntimes carries the workspace's referenced config-repository runtime
	// bundles: recipe digest, base digest, pinned image and egress metadata. A
	// snapshot using only catalogue bundles has no such key.
	DataRuntimes = "runtimes"
	// DataWorkflows carries the workspace's validated specialist workflow
	// definitions. A workspace without workflows has no such key.
	DataWorkflows = "workflows"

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

// SkillsConfigMapName is the immutable ConfigMap holding one version's skill
// content. The name is derived from the workspace and the short digest, so a
// run that pinned the version always reads the same files.
func SkillsConfigMapName(workspace, version string) string {
	short := version
	if len(short) > 12 {
		short = short[:12]
	}
	return ObjectPrefix + "skills-" + workspace + "-" + short
}

// labelVersion keeps a version digest inside a Kubernetes label value's
// 63-character limit. A sha256 digest is 64 characters, so the full value
// cannot be a label; the prefix is still specific enough to identify a
// retained version.
func labelVersion(version string) string {
	if len(version) <= 63 {
		return version
	}
	return version[:63]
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

	snapshot, err := r.snapshotFromConfigMap(workspace, object)
	if err != nil {
		return Snapshot{}, err
	}
	if snapshot.Version != pointerVersion {
		return Snapshot{}, fmt.Errorf(
			"%w: ConfigMap %s/%s has a different version %s than pointer %s names (%s)",
			ErrNotConfigured, r.Namespace, current, snapshot.Version, pointerName, pointerVersion,
		)
	}
	if err := r.preflight(ctx, snapshot); err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

var _ VersionLister = Reader{}
var _ VersionReader = Reader{}

// ListVersions returns the retained snapshot versions for one workspace
// newest first, marking the version the pointer currently names.
func (r Reader) ListVersions(ctx context.Context, workspace string) ([]SnapshotVersion, error) {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return nil, fmt.Errorf("%w: workspace id is empty", ErrNotConfigured)
	}
	if r.Client == nil {
		return nil, errors.New("factory config: no Kubernetes client configured")
	}
	configMaps := r.Client.CoreV1().ConfigMaps(r.Namespace)
	pointer, err := configMaps.Get(ctx, PointerName(workspace), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf(
			"%w: ConfigMap %s/%s is missing; run factoryctl sync to publish the workspace",
			ErrNotConfigured, r.Namespace, PointerName(workspace),
		)
	}
	if err != nil {
		return nil, fmt.Errorf("factory config: read pointer ConfigMap %s/%s: %w",
			r.Namespace, PointerName(workspace), err)
	}
	currentName := strings.TrimSpace(pointer.Data["current"])
	currentVersion := strings.TrimSpace(pointer.Data[DataVersion])
	list, err := configMaps.List(ctx, metav1.ListOptions{
		LabelSelector: LabelKind + "=" + KindSnapshot + "," + LabelWorkspace + "=" + workspace,
	})
	if err != nil {
		return nil, fmt.Errorf("factory config: list snapshot ConfigMaps for %s: %w", workspace, err)
	}
	versions := make([]SnapshotVersion, 0, len(list.Items))
	for i := range list.Items {
		object := &list.Items[i]
		version := strings.TrimSpace(object.Data[DataVersion])
		if version == "" {
			continue
		}
		versions = append(versions, SnapshotVersion{
			Version:   version,
			ConfigMap: object.Name,
			Current:   version == currentVersion || object.Name == currentName,
			CreatedAt: object.CreationTimestamp.Time.UTC(),
			Provenance: Provenance{
				Repository: object.Annotations[AnnotationRepository],
				Commit:     object.Annotations[AnnotationCommit],
			},
		})
	}
	sort.SliceStable(versions, func(i, j int) bool {
		if !versions[i].CreatedAt.Equal(versions[j].CreatedAt) {
			return versions[i].CreatedAt.After(versions[j].CreatedAt)
		}
		return versions[i].Version > versions[j].Version
	})
	return versions, nil
}

// ByVersion returns one immutable snapshot by its full version digest, without
// consulting the workspace pointer. Evidence can therefore read the
// configuration a review pinned even after a rollback to an earlier version.
// A pruned or never-published version returns ErrNotConfigured naming the
// snapshot ConfigMap; callers treat that as pinned config missing. Unlike
// Current it does not preflight runtime objects: reading configuration for
// evidence needs no skills volume or credential Secret.
func (r Reader) ByVersion(ctx context.Context, workspace, version string) (Snapshot, error) {
	if strings.TrimSpace(workspace) == "" {
		return Snapshot{}, fmt.Errorf("%w: workspace id is empty", ErrNotConfigured)
	}
	if r.Client == nil {
		return Snapshot{}, errors.New("factory config: no Kubernetes client configured")
	}
	version = strings.TrimSpace(version)
	if version == "" {
		return Snapshot{}, fmt.Errorf("%w: version is empty", ErrNotConfigured)
	}
	short := version
	if len(short) > 12 {
		short = short[:12]
	}
	name := PointerName(workspace) + "-" + short
	object, err := r.Client.CoreV1().ConfigMaps(r.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return Snapshot{}, fmt.Errorf(
			"%w: snapshot ConfigMap %s/%s for version %s is missing; it may have been pruned",
			ErrNotConfigured, r.Namespace, name, version,
		)
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("factory config: read snapshot ConfigMap %s/%s: %w",
			r.Namespace, name, err)
	}
	snapshot, err := r.snapshotFromConfigMap(workspace, object)
	if err != nil {
		return Snapshot{}, err
	}
	if snapshot.Version != version {
		return Snapshot{}, fmt.Errorf(
			"%w: ConfigMap %s/%s has a different version %s than requested version %s",
			ErrNotConfigured, r.Namespace, name, snapshot.Version, version,
		)
	}
	return snapshot, nil
}

// snapshotFromConfigMap decodes one immutable snapshot ConfigMap. Current and
// ByVersion share it, so a pinned read parses exactly what a live read parses.
func (r Reader) snapshotFromConfigMap(workspace string, object *corev1.ConfigMap) (Snapshot, error) {
	current := object.Name
	version := strings.TrimSpace(object.Data[DataVersion])
	if version == "" {
		return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s has no %q key",
			ErrNotConfigured, r.Namespace, current, DataVersion)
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
	if raw, ok := object.Data[DataSkills]; ok && strings.TrimSpace(raw) != "" {
		var skills skillData
		if err := json.Unmarshal([]byte(raw), &skills); err != nil {
			return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s key %q: %v",
				ErrNotConfigured, r.Namespace, current, DataSkills, err)
		}
		snapshot.SkillsConfigMap = skills.ConfigMap
		snapshot.SkillDigests = skills.Digests
	}
	if raw, ok := object.Data[DataMCP]; ok && strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &snapshot.MCPServers); err != nil {
			return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s key %q: %v",
				ErrNotConfigured, r.Namespace, current, DataMCP, err)
		}
	}
	// A snapshot written before squads existed carries no squad key, which
	// reads as a workspace with no column action.
	if raw, ok := object.Data[DataSquad]; ok && strings.TrimSpace(raw) != "" {
		var squad Squad
		if err := json.Unmarshal([]byte(raw), &squad); err != nil {
			return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s key %q: %v",
				ErrNotConfigured, r.Namespace, current, DataSquad, err)
		}
		snapshot.Squad = &squad
	}
	// A snapshot written before lessons existed carries no lessons key, which
	// reads as a workspace with no lessons.
	if raw, ok := object.Data[DataLessons]; ok && strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &snapshot.Lessons); err != nil {
			return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s key %q: %v",
				ErrNotConfigured, r.Namespace, current, DataLessons, err)
		}
	}
	// A snapshot written before members existed carries no members key, which
	// reads as a workspace with no directory.
	if raw, ok := object.Data[DataMembers]; ok && strings.TrimSpace(raw) != "" {
		var members MemberDirectory
		if err := json.Unmarshal([]byte(raw), &members); err != nil {
			return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s key %q: %v",
				ErrNotConfigured, r.Namespace, current, DataMembers, err)
		}
		snapshot.Members = &members
	}
	if raw, ok := object.Data[DataCompute]; ok && strings.TrimSpace(raw) != "" {
		var compute Compute
		if err := json.Unmarshal([]byte(raw), &compute); err != nil {
			return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s key %q: %v",
				ErrNotConfigured, r.Namespace, current, DataCompute, err)
		}
		snapshot.Compute = &compute
	}
	if raw, ok := object.Data[DataRuntimes]; ok && strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &snapshot.Runtimes); err != nil {
			return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s key %q: %v",
				ErrNotConfigured, r.Namespace, current, DataRuntimes, err)
		}
	}
	if raw, ok := object.Data[DataWorkflows]; ok && strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &snapshot.Workflows); err != nil {
			return Snapshot{}, fmt.Errorf("%w: ConfigMap %s/%s key %q: %v",
				ErrNotConfigured, r.Namespace, current, DataWorkflows, err)
		}
	}
	return snapshot, nil
}

// preflight checks the objects a snapshot names but does not embed: the
// immutable skills ConfigMap and each server's platform-owned credential
// Secret. Both are resolved here, before create mints a key, so a missing
// object is a 422 that names it rather than a pod that never starts. Skill
// content itself is not read: the run mounts the ConfigMap the snapshot pins.
func (r Reader) preflight(ctx context.Context, snapshot Snapshot) error {
	if snapshot.SkillsConfigMap != "" {
		if _, err := r.Client.CoreV1().ConfigMaps(r.Namespace).
			Get(ctx, snapshot.SkillsConfigMap, metav1.GetOptions{}); err != nil {
			if apierrors.IsNotFound(err) {
				return &PreflightError{Problem: fmt.Sprintf(
					"skills ConfigMap %s/%s is missing; publish the workspace with factoryctl sync",
					r.Namespace, snapshot.SkillsConfigMap,
				)}
			}
			return fmt.Errorf("factory config: read skills ConfigMap %s/%s: %w",
				r.Namespace, snapshot.SkillsConfigMap, err)
		}
	}

	names := make([]string, 0, len(snapshot.MCPServers))
	for name := range snapshot.MCPServers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		slot := snapshot.MCPServers[name].Credential
		if slot == "" {
			continue
		}
		secretName := mcpconfig.SecretName(snapshot.Workspace, slot)
		if _, err := r.Client.CoreV1().Secrets(r.Namespace).
			Get(ctx, secretName, metav1.GetOptions{}); err != nil {
			if apierrors.IsNotFound(err) {
				return &PreflightError{Problem: fmt.Sprintf(
					"mcp server %q needs Secret %s/%s, which is missing",
					name, r.Namespace, secretName,
				)}
			}
			return fmt.Errorf("factory config: read mcp credential Secret %s/%s: %w",
				r.Namespace, secretName, err)
		}
	}
	return nil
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
			if err := s.writeSkills(ctx, snapshot); err != nil {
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
		)
		if snapshot.SkillsConfigMap != "" {
			result.Written = append(result.Written,
				PlannedObject{Name: snapshot.SkillsConfigMap, Version: snapshot.Version})
		}
		result.Written = append(result.Written,
			PlannedObject{Name: PointerName(snapshot.Workspace), Version: snapshot.Version})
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
	// The skills ConfigMap is immutable and named by the same digest, so a
	// missing one means the version is incomplete and must be rewritten.
	if snapshot.SkillsConfigMap != "" {
		if _, err := configMaps.Get(ctx, snapshot.SkillsConfigMap, metav1.GetOptions{}); err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, fmt.Errorf("factory sync: read skills %s/%s: %w",
				s.Namespace, snapshot.SkillsConfigMap, err)
		}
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
				LabelVersion:   labelVersion(snapshot.Version),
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

// skillsIndex is the manifest a later mount reads: it maps each skill and file
// to the ConfigMap key holding its content. Kubernetes forbids "/" in a key,
// so nested paths need this indirection; a projected volume builds the
// directories from it.
type skillsIndex struct {
	Skills map[string]skillsIndexEntry `json:"skills"`
}

type skillsIndexEntry struct {
	Digest string            `json:"digest"`
	Files  map[string]string `json:"files"`
}

// writeSkills publishes one version's skill content as an immutable ConfigMap
// beside its snapshot. It is written before the pointer moves, so the pointer
// never names a missing object.
func (s Syncer) writeSkills(ctx context.Context, snapshot Snapshot) error {
	if snapshot.SkillsConfigMap == "" {
		return nil
	}
	configMaps := s.Client.CoreV1().ConfigMaps(s.Namespace)
	existing, err := configMaps.Get(ctx, snapshot.SkillsConfigMap, metav1.GetOptions{})
	if err == nil {
		if existing.Labels[LabelVersion] != labelVersion(snapshot.Version) {
			return fmt.Errorf("factory sync: ConfigMap %s/%s exists with a different version %q",
				s.Namespace, snapshot.SkillsConfigMap, existing.Labels[LabelVersion])
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("factory sync: read skills %s/%s: %w", s.Namespace, snapshot.SkillsConfigMap, err)
	}

	data, err := skillsConfigMapData(snapshot.SkillFiles, snapshot.SkillDigests)
	if err != nil {
		return err
	}
	immutable := true
	object := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapshot.SkillsConfigMap,
			Namespace: s.Namespace,
			Labels: map[string]string{
				LabelKind:      KindSkills,
				LabelWorkspace: snapshot.Workspace,
				LabelVersion:   labelVersion(snapshot.Version),
			},
			Annotations: snapshot.Provenance.annotations(),
		},
		Immutable: &immutable,
		Data:      data,
	}
	if _, err := configMaps.Create(ctx, object, metav1.CreateOptions{}); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("factory sync: create skills %s/%s: %w",
			s.Namespace, snapshot.SkillsConfigMap, err)
	}
	return nil
}

// skillsConfigMapData lays the content out as one key per file plus an index.
// Keys are assigned in sorted (skill, path) order, so the same version always
// produces the same object.
func skillsConfigMapData(files map[string]map[string][]byte, digests map[string]string) (map[string]string, error) {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)

	data := make(map[string]string)
	index := skillsIndex{Skills: make(map[string]skillsIndexEntry, len(files))}
	key := 0
	for _, name := range names {
		paths := make([]string, 0, len(files[name]))
		for path := range files[name] {
			paths = append(paths, path)
		}
		sort.Strings(paths)
		entry := skillsIndexEntry{
			Digest: digests[name],
			Files:  make(map[string]string, len(paths)),
		}
		for _, path := range paths {
			contentKey := "f" + strconv.Itoa(key)
			key++
			data[contentKey] = string(files[name][path])
			entry.Files[path] = contentKey
		}
		index.Skills[name] = entry
	}
	encoded, err := json.Marshal(index)
	if err != nil {
		return nil, fmt.Errorf("encode skills index: %w", err)
	}
	data["index.json"] = string(encoded)
	return data, nil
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
			DataSkills:  snapshot.SkillsConfigMap,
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
	names := []string{snapshot.Name, PointerName(snapshot.Workspace)}
	if snapshot.SkillsConfigMap != "" {
		names = append(names, snapshot.SkillsConfigMap)
	}
	for _, name := range names {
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

// retain keeps the newest Keep snapshot versions and never deletes the current
// one. A version's skills ConfigMap is retained and pruned with its snapshot,
// and the one the pointer names is never deleted.
func (s Syncer) retain(ctx context.Context, snapshot Snapshot) error {
	keep := s.Keep
	if keep <= 0 {
		keep = DefaultKeep
	}
	list, err := s.Client.CoreV1().ConfigMaps(s.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: LabelWorkspace + "=" + snapshot.Workspace,
	})
	if err != nil {
		return fmt.Errorf("factory sync: list snapshots for %s: %w", snapshot.Workspace, err)
	}

	var snapshots, skills []corev1.ConfigMap
	for _, object := range list.Items {
		if object.Labels[LabelWorkspace] != snapshot.Workspace {
			continue
		}
		switch object.Labels[LabelKind] {
		case KindSnapshot:
			snapshots = append(snapshots, object)
		case KindSkills:
			skills = append(skills, object)
		}
	}
	sort.Slice(snapshots, func(i, j int) bool {
		left, right := snapshots[i].CreationTimestamp, snapshots[j].CreationTimestamp
		if left.Equal(&right) {
			return snapshots[i].Name < snapshots[j].Name
		}
		return left.Before(&right)
	})

	// The newest versions plus the current one survive. A version is its full
	// digest, which the snapshot carries as data and the skills ConfigMap as a
	// label.
	retained := make(map[string]bool, keep+1)
	retained[snapshot.Version] = true
	for i := len(snapshots) - 1; i >= 0 && len(retained) < keep; i-- {
		retained[snapshots[i].Data[DataVersion]] = true
	}
	// Skills ConfigMaps carry the truncated digest as their label, so the
	// retention set is compared in the same form.
	retainedLabels := make(map[string]bool, len(retained))
	for version := range retained {
		retainedLabels[labelVersion(version)] = true
	}

	configMaps := s.Client.CoreV1().ConfigMaps(s.Namespace)
	for _, object := range snapshots {
		version := object.Data[DataVersion]
		if retained[version] || object.Name == snapshot.Name {
			continue
		}
		if err := configMaps.Delete(ctx, object.Name, metav1.DeleteOptions{}); err != nil {
			return fmt.Errorf("factory sync: delete old snapshot %s/%s: %w", s.Namespace, object.Name, err)
		}
	}
	for _, object := range skills {
		version := object.Labels[LabelVersion]
		if retainedLabels[version] || object.Name == snapshot.SkillsConfigMap {
			continue
		}
		if err := configMaps.Delete(ctx, object.Name, metav1.DeleteOptions{}); err != nil {
			return fmt.Errorf("factory sync: delete old skills %s/%s: %w", s.Namespace, object.Name, err)
		}
	}
	return nil
}
