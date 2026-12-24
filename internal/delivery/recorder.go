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
	"encoding/json"
	"errors"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/agentarchdev/agentarch/internal/principal"
)

// Recorder marks a delivery as handled.
type Recorder interface {
	// Record marks deliveryID as handled and reports whether this call was
	// the first. A false result with a nil error is a duplicate.
	Record(ctx context.Context, deliveryID string) (bool, error)
	// RecordIntake writes the full intake record for a delivery once and
	// reports whether this call created it. A duplicate never rewrites the
	// existing record.
	RecordIntake(ctx context.Context, intake Intake) (bool, error)
	// Handled reports whether deliveryID was already recorded, without
	// writing. The webhook handler reads it before waking a card that may
	// have closed.
	Handled(ctx context.Context, deliveryID string) (bool, error)
}

// Sender is the provider actor a delivery named.
type Sender struct {
	Login  string `json:"login,omitempty"`
	Type   string `json:"type,omitempty"`
	ID     string `json:"id,omitempty"`
	NodeID string `json:"node_id,omitempty"`
}

// CardTarget names the card a delivery was resolved to.
type CardTarget struct {
	Workspace string `json:"workspace,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Project   string `json:"project,omitempty"`
	Item      string `json:"item,omitempty"`
}

// CommandFacts are the bounded facts about what a delivery asked the card to
// do. A board move carries its source and target columns; an issue comment
// carries the parsed /answer command, the comment and repository it came from,
// and whether it parsed. A malformed or refused command still keeps its parse
// facts here even though it records no answer.
type CommandFacts struct {
	// Kind is "move" for a board move, "answer" for an /answer comment, or
	// "comment" for another issue comment.
	Kind string `json:"kind,omitempty"`
	// From and To are the source and target columns of a board move.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	// Issue-comment command facts. The ids and reason are bounded.
	QuestionID string `json:"question_id,omitempty"`
	OptionID   string `json:"option_id,omitempty"`
	Reason     string `json:"reason,omitempty"`
	CommentID  string `json:"comment_id,omitempty"`
	Repository string `json:"repository,omitempty"`
	// Valid reports whether the command parsed; a malformed command is still
	// recorded with Valid false and a bounded Problem.
	Valid   bool   `json:"valid"`
	Problem string `json:"problem,omitempty"`
}

// Intake is the durable record of one accepted delivery: what arrived, from
// whom, which card it targeted, how the sender was resolved, and what command
// it carried.
type Intake struct {
	DeliveryID    string              `json:"delivery_id"`
	Provider      string              `json:"provider,omitempty"`
	Event         string              `json:"event,omitempty"`
	Action        string              `json:"action,omitempty"`
	Sender        Sender              `json:"sender,omitempty"`
	Principal     principal.Principal `json:"principal,omitempty"`
	Card          CardTarget          `json:"card,omitempty"`
	Command       *CommandFacts       `json:"command,omitempty"`
	PayloadDigest string              `json:"payload_digest,omitempty"`
	ReceivedAt    time.Time           `json:"received_at"`
	Outcome       string              `json:"outcome,omitempty"`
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
	// DataRecord is the ConfigMap key holding the JSON intake record.
	DataRecord = "record"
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
	id := strings.TrimSpace(deliveryID)
	if id == "" {
		return false, errors.New("delivery: delivery id is required")
	}
	return k.createRecord(ctx, id, nil)
}

// RecordIntake creates the delivery's ConfigMap with the full JSON intake
// record in its record key. The object stays create-only at the same
// deterministic name, so a duplicate never rewrites the first record.
func (k K8s) RecordIntake(ctx context.Context, intake Intake) (bool, error) {
	id := strings.TrimSpace(intake.DeliveryID)
	if id == "" {
		return false, errors.New("delivery: delivery id is required")
	}
	if intake.ReceivedAt.IsZero() {
		intake.ReceivedAt = time.Now().UTC()
	}
	intake.DeliveryID = id
	raw, err := json.Marshal(intake)
	if err != nil {
		return false, err
	}
	return k.createRecord(ctx, id, map[string]string{DataRecord: string(raw)})
}

// GetIntake reads a previously recorded intake. A missing record is not an
// error: found is false. It never writes.
func (k K8s) GetIntake(ctx context.Context, deliveryID string) (Intake, bool, error) {
	if k.Client == nil {
		return Intake{}, false, errors.New("delivery: recorder has no Kubernetes client")
	}
	id := strings.TrimSpace(deliveryID)
	if id == "" {
		return Intake{}, false, errors.New("delivery: delivery id is required")
	}
	object, err := k.Client.CoreV1().ConfigMaps(k.Namespace).
		Get(ctx, Name(id), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return Intake{}, false, nil
	}
	if err != nil {
		return Intake{}, false, err
	}
	var intake Intake
	if err := json.Unmarshal([]byte(object.Data[DataRecord]), &intake); err != nil {
		return Intake{}, false, err
	}
	return intake, true, nil
}

func (k K8s) createRecord(ctx context.Context, id string, data map[string]string) (bool, error) {
	if k.Client == nil {
		return false, errors.New("delivery: recorder has no Kubernetes client")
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
		Data: data,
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
