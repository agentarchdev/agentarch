// Package delivery records that one provider delivery was handled.
//
// A redelivered event must not start a second run. The event's own id is the
// idempotency key: the first record wins, and every later attempt is a
// duplicate. The record lives outside the workflow so it still answers after
// the workflow has closed.
package delivery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Recorder marks a delivery as handled.
type Recorder interface {
	// Record marks deliveryID as handled and reports whether this call was
	// the first. A false result with a nil error is a duplicate.
	Record(ctx context.Context, deliveryID string) (bool, error)
	// Handled reports whether deliveryID was already recorded, without
	// writing. The webhook handler reads it before waking a card that may
	// have closed.
	Handled(ctx context.Context, deliveryID string) (bool, error)
}

// Object naming. The name is derived from the delivery id, so a create is the
// only operation and a duplicate is a conflict rather than a read-then-write
// race.
const (
	ObjectPrefix   = "agentarch-delivery-"
	LabelKind      = "agentarch/delivery"
	LabelKindValue = "webhook"
	// AnnotationID carries the provider's own id, which the object name
	// hashes.
	AnnotationID = "agentarch/delivery.id"
)

// Name is the ConfigMap name for one delivery id.
func Name(deliveryID string) string {
	sum := sha256.Sum256([]byte(deliveryID))
	return ObjectPrefix + hex.EncodeToString(sum[:16])
}

// K8s records deliveries as create-only ConfigMaps. The control plane already
// holds namespace-wide ConfigMap write for factory snapshots, so this adds no
// RBAC. A ConfigMap is enough for slice 1; the record only has to outlive the
// workflow, and it is replaced by a database row when the platform has one.
type K8s struct {
	Client    kubernetes.Interface
	Namespace string
}

// Record creates the delivery's ConfigMap. An existing object means the
// delivery was already handled, which is a duplicate and not an error.
func (k K8s) Record(ctx context.Context, deliveryID string) (bool, error) {
	if k.Client == nil {
		return false, errors.New("delivery: recorder has no Kubernetes client")
	}
	id := strings.TrimSpace(deliveryID)
	if id == "" {
		return false, errors.New("delivery: delivery id is required")
	}
	object := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      Name(id),
			Namespace: k.Namespace,
			Labels:    map[string]string{LabelKind: LabelKindValue},
			Annotations: map[string]string{
				AnnotationID: id,
			},
		},
	}
	if _, err := k.Client.CoreV1().ConfigMaps(k.Namespace).
		Create(ctx, object, metav1.CreateOptions{}); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Handled reports whether the delivery's record exists. A missing record is
// not an error: it means the delivery has not been handled yet.
func (k K8s) Handled(ctx context.Context, deliveryID string) (bool, error) {
	if k.Client == nil {
		return false, errors.New("delivery: recorder has no Kubernetes client")
	}
	id := strings.TrimSpace(deliveryID)
	if id == "" {
		return false, errors.New("delivery: delivery id is required")
	}
	if _, err := k.Client.CoreV1().ConfigMaps(k.Namespace).
		Get(ctx, Name(id), metav1.GetOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
