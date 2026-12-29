package rejection

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ListFilter bounds the read-only rejection and lesson-lifecycle views.
type ListFilter struct {
	Workspace string
	Source    string
	Status    string
	Since     time.Time
	Limit     int
}

// LessonLifecycle joins one rejection record with the lesson-loop records
// written for it, when they exist.
type LessonLifecycle struct {
	Record  Record          `json:"record"`
	Outcome *Outcome        `json:"outcome,omitempty"`
	Publish *PublishOutcome `json:"publish,omitempty"`
	Retire  *RetireRecord   `json:"retire,omitempty"`
}

// Reader is the read-only rejection store surface used by the API and MCP
// tools. K8s satisfies it.
type Reader interface {
	GetRejection(ctx context.Context, rejectionID string) (Record, error)
	GetOutcome(ctx context.Context, rejectionID string) (Outcome, error)
	GetPublishOutcome(ctx context.Context, rejectionID string) (PublishOutcome, error)
	GetRetire(ctx context.Context, rejectionID string) (RetireRecord, error)
	GetSignal(ctx context.Context, identifier string) (Signal, error)
	List(ctx context.Context, filter ListFilter) ([]Record, error)
	ListLifecycle(ctx context.Context, filter ListFilter) ([]LessonLifecycle, error)
}

var _ Reader = K8s{}

func normalizeListFilter(filter ListFilter) ListFilter {
	filter.Workspace = strings.TrimSpace(filter.Workspace)
	filter.Source = strings.TrimSpace(filter.Source)
	filter.Status = strings.TrimSpace(filter.Status)
	filter.Since = filter.Since.UTC()
	if filter.Limit <= 0 {
		filter.Limit = 50
	}
	if filter.Limit > 200 {
		filter.Limit = 200
	}
	return filter
}

func (f ListFilter) matches(record Record) bool {
	if f.Workspace != "" && record.Workspace != f.Workspace {
		return false
	}
	if f.Source != "" && record.Source != f.Source {
		return false
	}
	if f.Status != "" && record.Status != f.Status {
		return false
	}
	if !f.Since.IsZero() && record.CreatedAt.Before(f.Since) {
		return false
	}
	return true
}

func sortRecordsNewestFirst(records []Record) {
	sort.SliceStable(records, func(i, j int) bool {
		if !records[i].CreatedAt.Equal(records[j].CreatedAt) {
			return records[i].CreatedAt.After(records[j].CreatedAt)
		}
		return records[i].ID < records[j].ID
	})
}

// List returns bounded rejection records newest first. Malformed ConfigMaps
// are skipped so one bad object cannot block the read view.
func (k K8s) List(ctx context.Context, filter ListFilter) ([]Record, error) {
	if k.Client == nil {
		return nil, errors.New("rejection: recorder has no Kubernetes client")
	}
	filter = normalizeListFilter(filter)
	list, err := k.Client.CoreV1().ConfigMaps(k.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: LabelKind + "=" + LabelRecord,
	})
	if err != nil {
		return nil, err
	}
	records := make([]Record, 0, len(list.Items))
	for i := range list.Items {
		raw := strings.TrimSpace(list.Items[i].Data[DataRecord])
		if raw == "" {
			continue
		}
		var record Record
		if json.Unmarshal([]byte(raw), &record) != nil || record.ID == "" {
			continue
		}
		if !filter.matches(record) {
			continue
		}
		records = append(records, record)
	}
	sortRecordsNewestFirst(records)
	if len(records) > filter.Limit {
		records = records[:filter.Limit]
	}
	return records, nil
}

// ListLifecycle returns rejection records joined with their turn, publish,
// and retirement records newest first in one Kubernetes list call.
func (k K8s) ListLifecycle(ctx context.Context, filter ListFilter) ([]LessonLifecycle, error) {
	if k.Client == nil {
		return nil, errors.New("rejection: recorder has no Kubernetes client")
	}
	filter = normalizeListFilter(filter)
	list, err := k.Client.CoreV1().ConfigMaps(k.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: LabelKind,
	})
	if err != nil {
		return nil, err
	}
	outcomes := make(map[string]Outcome)
	publishes := make(map[string]PublishOutcome)
	retires := make(map[string]RetireRecord)
	var records []Record
	for i := range list.Items {
		object := &list.Items[i]
		raw := strings.TrimSpace(object.Data[DataRecord])
		if raw == "" {
			continue
		}
		switch object.Labels[LabelKind] {
		case LabelRecord:
			var record Record
			if json.Unmarshal([]byte(raw), &record) == nil && record.ID != "" {
				records = append(records, record)
			}
		case LabelOutcome:
			var outcome Outcome
			if json.Unmarshal([]byte(raw), &outcome) == nil && outcome.RejectionID != "" {
				outcomes[outcome.RejectionID] = outcome
			}
		case LabelPublish:
			var publish PublishOutcome
			if json.Unmarshal([]byte(raw), &publish) == nil && publish.RejectionID != "" {
				publishes[publish.RejectionID] = publish
			}
		case LabelRetire:
			var retire RetireRecord
			if json.Unmarshal([]byte(raw), &retire) == nil && retire.RejectionID != "" {
				retires[retire.RejectionID] = retire
			}
		}
	}
	filtered := make([]Record, 0, len(records))
	for _, record := range records {
		if filter.matches(record) {
			filtered = append(filtered, record)
		}
	}
	sortRecordsNewestFirst(filtered)
	if len(filtered) > filter.Limit {
		filtered = filtered[:filter.Limit]
	}
	items := make([]LessonLifecycle, 0, len(filtered))
	for _, record := range filtered {
		item := LessonLifecycle{Record: record}
		if outcome, ok := outcomes[record.ID]; ok {
			value := outcome
			item.Outcome = &value
		}
		if publish, ok := publishes[record.ID]; ok {
			value := publish
			item.Publish = &value
		}
		if retire, ok := retires[record.ID]; ok {
			value := retire
			item.Retire = &value
		}
		items = append(items, item)
	}
	return items, nil
}
