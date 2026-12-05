package memory

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
)

var ErrManagementInvalid = errors.New("Enterprise Memory management request invalid")

// ValidationError preserves the stable public failure code while keeping the
// Enterprise owner independent from transport/application error envelopes.
type ValidationError struct {
	Code string
}

func (failure *ValidationError) Error() string {
	if failure == nil || failure.Code == "" {
		return ErrManagementInvalid.Error()
	}
	return ErrManagementInvalid.Error() + ": " + failure.Code
}

func (*ValidationError) Unwrap() error { return ErrManagementInvalid }

func ValidationCode(err error) string {
	var failure *ValidationError
	if errors.As(err, &failure) && failure.Code != "" {
		return failure.Code
	}
	return "memory_invalid"
}

func invalid(code string) error { return &ValidationError{Code: code} }

// ManagementRepository is the complete persistence port of the Enterprise
// Memory owner. Memory is a point lookup used by update/CAS preparation; it
// deliberately avoids loading the entire owner collection for one item.
type ManagementRepository interface {
	Memories(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationMemory, error)
	WriteMemory(context.Context, agentsdk.ConversationMemoryWrite, agentsdk.ConversationAuthority) (agentsdk.ConversationMemory, error)
	DeleteMemory(context.Context, string, int64, agentsdk.ConversationAuthority) error
	Get(context.Context, string, agentsdk.ConversationAuthority) (agentsdk.Conversation, error)
	Run(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error)
}

type memoryPointReader interface {
	Memory(context.Context, string, agentsdk.ConversationAuthority) (agentsdk.ConversationMemory, error)
}

type Clock interface {
	Now() time.Time
}

type ManagementService struct {
	repository ManagementRepository
	clock      Clock
}

func NewManagementService(repository ManagementRepository, clock Clock) (*ManagementService, error) {
	if repository == nil || clock == nil {
		return nil, fmt.Errorf("Enterprise Memory management dependencies are incomplete")
	}
	return &ManagementService{repository: repository, clock: clock}, nil
}

func (service *ManagementService) Memories(ctx context.Context, authority agentsdk.ConversationAuthority) ([]agentsdk.ConversationMemory, error) {
	items, err := service.repository.Memories(ctx, authority)
	if err != nil {
		return nil, fmt.Errorf("read Enterprise Memory collection: %w", err)
	}
	for index := range items {
		items[index] = Normalize(items[index])
	}
	return items, nil
}

func (service *ManagementService) WriteMemory(ctx context.Context, input agentsdk.ConversationMemoryWrite, authority agentsdk.ConversationAuthority) (agentsdk.ConversationMemory, error) {
	prepared, err := service.prepareWrite(ctx, input, authority)
	if err != nil {
		return agentsdk.ConversationMemory{}, err
	}
	memory, err := service.repository.WriteMemory(ctx, prepared, authority)
	if err != nil {
		return agentsdk.ConversationMemory{}, fmt.Errorf("write Enterprise Memory %q: %w", prepared.ID, err)
	}
	return Normalize(memory), nil
}

func (service *ManagementService) DeleteMemory(ctx context.Context, id string, revision int64, authority agentsdk.ConversationAuthority) error {
	id = strings.TrimSpace(id)
	if !validKey(id) || revision < 1 {
		return invalid("memory_invalid")
	}
	if err := service.repository.DeleteMemory(ctx, id, revision, authority); err != nil {
		return fmt.Errorf("delete Enterprise Memory %q revision %d: %w", id, revision, err)
	}
	return nil
}

func Normalize(memory agentsdk.ConversationMemory) agentsdk.ConversationMemory {
	if memory.Kind == "" {
		memory.Kind = agentsdk.ConversationMemoryKindUserPreference
	}
	if memory.Scope.Kind == "" {
		memory.Scope.Kind = agentsdk.ConversationMemoryScopeTenant
	}
	if memory.Status == "" {
		memory.Status = agentsdk.AgentMemoryStatusActive
	}
	memory.AppliesTo = NormalizeTopics(memory.AppliesTo)
	if memory.Source != nil {
		source := *memory.Source
		source.CapturedAt = source.CapturedAt.UTC()
		memory.Source = &source
	}
	if memory.Correction != nil {
		correction := *memory.Correction
		memory.Correction = &correction
	}
	return memory
}

func NormalizeTopics(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		key := strings.ToLower(value)
		if value == "" {
			continue
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, value)
	}
	return out
}

func (service *ManagementService) prepareWrite(ctx context.Context, input agentsdk.ConversationMemoryWrite, authority agentsdk.ConversationAuthority) (agentsdk.ConversationMemoryWrite, error) {
	preservedAutomaticSource := false
	input.ID = strings.TrimSpace(input.ID)
	input.Kind = strings.TrimSpace(input.Kind)
	input.Title = strings.TrimSpace(input.Title)
	input.Content = strings.TrimSpace(input.Content)
	input.Scope.Kind = strings.TrimSpace(input.Scope.Kind)
	input.Scope.ProjectID = strings.TrimSpace(input.Scope.ProjectID)
	input.Scope.ConversationID = strings.TrimSpace(input.Scope.ConversationID)
	input.Scope.TaskID = strings.TrimSpace(input.Scope.TaskID)
	input.Uncertainty = strings.TrimSpace(input.Uncertainty)
	input.CorrectionReason = strings.TrimSpace(input.CorrectionReason)
	input.Status = strings.TrimSpace(input.Status)
	input.SupersedesID = strings.TrimSpace(input.SupersedesID)
	input.AppliesTo = NormalizeTopics(input.AppliesTo)
	if input.Kind == "" {
		input.Kind = agentsdk.ConversationMemoryKindUserPreference
	}
	if input.Scope.Kind == "" {
		input.Scope.Kind = agentsdk.ConversationMemoryScopeTenant
	}
	if input.Status == "" {
		input.Status = agentsdk.AgentMemoryStatusActive
	}
	if !validWrite(input) {
		return agentsdk.ConversationMemoryWrite{}, invalid("memory_invalid")
	}
	for _, topic := range input.AppliesTo {
		if !validText(topic, 64, true) {
			return agentsdk.ConversationMemoryWrite{}, invalid("memory_invalid")
		}
	}
	if input.Kind == agentsdk.ConversationMemoryKindTaskContext && (input.Scope.Kind == agentsdk.ConversationMemoryScopeTenant || input.Scope.Kind == agentsdk.ConversationMemoryScopeProject) {
		return agentsdk.ConversationMemoryWrite{}, invalid("memory_scope_invalid")
	}
	switch input.Scope.Kind {
	case agentsdk.ConversationMemoryScopeTenant:
		input.Scope.ProjectID, input.Scope.ConversationID, input.Scope.TaskID = "", "", ""
	case agentsdk.ConversationMemoryScopeProject:
		if input.Scope.ProjectID == "" {
			return agentsdk.ConversationMemoryWrite{}, invalid("memory_scope_invalid")
		}
		input.Scope.ConversationID, input.Scope.TaskID = "", ""
	case agentsdk.ConversationMemoryScopeConversation:
		if input.Scope.ConversationID == "" {
			return agentsdk.ConversationMemoryWrite{}, invalid("memory_scope_invalid")
		}
		if _, err := service.repository.Get(ctx, input.Scope.ConversationID, authority); err != nil {
			return agentsdk.ConversationMemoryWrite{}, fmt.Errorf("validate Enterprise Memory Conversation scope: %w", err)
		}
		input.Scope.ProjectID, input.Scope.TaskID = "", ""
	case agentsdk.ConversationMemoryScopeTask:
		if input.Scope.TaskID == "" {
			return agentsdk.ConversationMemoryWrite{}, invalid("memory_scope_invalid")
		}
		tasks, ok := service.repository.(agentpersistence.ConversationTaskReadRepository)
		if !ok {
			return agentsdk.ConversationMemoryWrite{}, invalid("memory_scope_invalid")
		}
		task, err := tasks.ConversationTask(ctx, input.Scope.TaskID, authority)
		if err != nil {
			return agentsdk.ConversationMemoryWrite{}, fmt.Errorf("validate Enterprise Memory Task scope: %w", err)
		}
		input.Scope.ProjectID = ""
		input.Scope.ConversationID = task.SourceConversationID
	}
	if input.ExpectedRevision > 0 && input.Source == nil {
		reader, ok := service.repository.(memoryPointReader)
		if !ok {
			return agentsdk.ConversationMemoryWrite{}, fmt.Errorf("Enterprise Memory point-read persistence is unavailable")
		}
		current, err := reader.Memory(ctx, input.ID, authority)
		if err != nil {
			return agentsdk.ConversationMemoryWrite{}, fmt.Errorf("read current Enterprise Memory %q: %w", input.ID, err)
		}
		input.Source = current.Source
		preservedAutomaticSource = input.Source != nil && input.Source.Kind == "automatic_candidate"
	}
	now := service.clock.Now().UTC()
	if input.Source == nil {
		input.Source = &agentsdk.ConversationMemorySource{Kind: "manual", CapturedAt: now}
	} else {
		source := normalizeSource(*input.Source)
		if !preservedAutomaticSource {
			source.CapturedAt = now
		}
		input.Source = &source
	}
	if input.CorrectionReason != "" {
		input.Source.Kind = "user_correction"
		input.Source.ProviderKey, input.Source.SourceID, input.Source.SourceRevision, input.Source.URI = "", "", "", ""
		input.Source.CapturedAt = now
		preservedAutomaticSource = false
	}
	if preservedAutomaticSource {
		if !validAutomaticSource(*input.Source) {
			return agentsdk.ConversationMemoryWrite{}, invalid("memory_source_invalid")
		}
	} else if err := service.validateSource(ctx, *input.Source, authority); err != nil {
		return agentsdk.ConversationMemoryWrite{}, err
	}
	return input, nil
}

func validWrite(input agentsdk.ConversationMemoryWrite) bool {
	return validKey(input.ID) && validText(input.Title, 128, true) && validText(input.Content, 512, true) && input.ExpectedRevision >= 0 &&
		validKind(input.Kind) && validScopeKind(input.Scope.Kind) && len(input.AppliesTo) <= 16 && validText(input.Uncertainty, 512, false) &&
		validText(input.CorrectionReason, 512, false) && finiteUnit(input.Importance) && finiteUnit(input.Confidence) && validStatus(input.Status) &&
		(input.SupersedesID == "" || validKey(input.SupersedesID) && input.SupersedesID != input.ID) &&
		(input.ValidFrom == nil || input.ValidUntil == nil || input.ValidUntil.After(*input.ValidFrom))
}

func (service *ManagementService) validateSource(ctx context.Context, source agentsdk.ConversationMemorySource, authority agentsdk.ConversationAuthority) error {
	if !validAutomaticSource(source) || source.ProviderKey != "" || source.SourceID != "" || source.SourceRevision != "" || source.URI != "" {
		return invalid("memory_source_invalid")
	}
	switch source.Kind {
	case "manual", "user_request", "user_correction", "task_feedback":
	default:
		return invalid("memory_source_invalid")
	}
	if source.MessageID != "" && source.ConversationID == "" || source.RunID != "" && source.ConversationID == "" || source.ArtifactID == "" && source.ArtifactVersion != 0 || source.ArtifactID != "" && source.ArtifactVersion < 1 || source.Kind == "task_feedback" && (source.TaskID == "" || source.FeedbackID == "") || source.FeedbackID != "" && source.Kind != "task_feedback" {
		return invalid("memory_source_invalid")
	}
	if source.ConversationID != "" {
		if _, err := service.repository.Get(ctx, source.ConversationID, authority); err != nil {
			return fmt.Errorf("validate Enterprise Memory source Conversation: %w", err)
		}
	}
	if source.MessageID != "" {
		history, ok := service.repository.(agentpersistence.ConversationHistoryRepository)
		if !ok {
			return invalid("memory_source_invalid")
		}
		message, err := history.HistoryMessage(ctx, source.ConversationID, source.MessageID, authority)
		if err != nil {
			return fmt.Errorf("validate Enterprise Memory source Message: %w", err)
		}
		if source.RunID != "" && message.RunID != source.RunID {
			return invalid("memory_source_invalid")
		}
	}
	if source.RunID != "" {
		if _, err := service.repository.Run(ctx, source.ConversationID, source.RunID, authority); err != nil {
			return fmt.Errorf("validate Enterprise Memory source Run: %w", err)
		}
	}
	var sourceTask *agentsdk.ConversationTask
	if source.TaskID != "" {
		tasks, ok := service.repository.(agentpersistence.ConversationTaskReadRepository)
		if !ok {
			return invalid("memory_source_invalid")
		}
		task, err := tasks.ConversationTask(ctx, source.TaskID, authority)
		if err != nil {
			return fmt.Errorf("validate Enterprise Memory source Task: %w", err)
		}
		if source.ConversationID != "" && source.ConversationID != task.SourceConversationID && source.ConversationID != task.ExecutionConversationID || source.RunID != "" && source.RunID != task.SourceRunID && source.RunID != task.ExecutionRunID {
			return invalid("memory_source_invalid")
		}
		sourceTask = &task
	}
	if source.ArtifactID != "" {
		artifacts, ok := service.repository.(agentpersistence.ConversationArtifactRepository)
		if !ok {
			return invalid("memory_source_invalid")
		}
		record, err := artifacts.ArtifactRecord(ctx, source.ArtifactID, source.ArtifactVersion, authority)
		if err != nil {
			return fmt.Errorf("validate Enterprise Memory source Artifact: %w", err)
		}
		artifact := record.Artifact
		if source.ConversationID != "" && artifact.SourceConversationID != source.ConversationID || source.RunID != "" && artifact.SourceRunID != source.RunID || sourceTask != nil && artifact.SourceRunID != sourceTask.ExecutionRunID {
			return invalid("memory_source_invalid")
		}
	}
	if source.FeedbackID != "" {
		feedback, ok := service.repository.(agentpersistence.ConversationImprovementRepository)
		if !ok {
			return invalid("memory_source_invalid")
		}
		items, err := feedback.ConversationCapabilityFeedbacks(ctx, []string{source.FeedbackID}, authority)
		if err != nil {
			return fmt.Errorf("validate Enterprise Memory source Feedback: %w", err)
		}
		if len(items) != 1 || items[0].ID != source.FeedbackID || items[0].TaskID != source.TaskID || source.RunID != "" && items[0].RunID != source.RunID || source.ArtifactID != "" && (items[0].ArtifactID != source.ArtifactID || items[0].ArtifactVersion != source.ArtifactVersion) {
			return invalid("memory_source_invalid")
		}
	}
	return nil
}

func normalizeSource(source agentsdk.ConversationMemorySource) agentsdk.ConversationMemorySource {
	source.Kind = strings.TrimSpace(source.Kind)
	source.ProviderKey = strings.TrimSpace(source.ProviderKey)
	source.SourceID = strings.TrimSpace(source.SourceID)
	source.SourceRevision = strings.TrimSpace(source.SourceRevision)
	source.URI = strings.TrimSpace(source.URI)
	source.ConversationID = strings.TrimSpace(source.ConversationID)
	source.MessageID = strings.TrimSpace(source.MessageID)
	source.RunID = strings.TrimSpace(source.RunID)
	source.TaskID = strings.TrimSpace(source.TaskID)
	source.ArtifactID = strings.TrimSpace(source.ArtifactID)
	source.FeedbackID = strings.TrimSpace(source.FeedbackID)
	return source
}

func validAutomaticSource(source agentsdk.ConversationMemorySource) bool {
	return len(source.Kind) <= 128 && len(source.ProviderKey) <= 128 && len(source.SourceID) <= 512 && len(source.SourceRevision) <= 128 && len(source.URI) <= 2048 &&
		len(source.ConversationID) <= 96 && len(source.MessageID) <= 96 && len(source.RunID) <= 96 && len(source.TaskID) <= 96 && len(source.ArtifactID) <= 96 && len(source.FeedbackID) <= 96
}

func validKind(kind string) bool {
	switch kind {
	case agentsdk.ConversationMemoryKindUserPreference, agentsdk.ConversationMemoryKindProjectFact, agentsdk.ConversationMemoryKindTaskContext:
		return true
	default:
		return false
	}
}

func validScopeKind(kind string) bool {
	switch kind {
	case agentsdk.ConversationMemoryScopeTenant, agentsdk.ConversationMemoryScopeProject, agentsdk.ConversationMemoryScopeConversation, agentsdk.ConversationMemoryScopeTask:
		return true
	default:
		return false
	}
}

func validStatus(status string) bool {
	switch status {
	case agentsdk.AgentMemoryStatusCandidate, agentsdk.AgentMemoryStatusActive, agentsdk.AgentMemoryStatusSuperseded, agentsdk.AgentMemoryStatusContradicted, agentsdk.AgentMemoryStatusExpired, agentsdk.AgentMemoryStatusRetracted:
		return true
	default:
		return false
	}
}

func validText(value string, maximum int, required bool) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0) && len(value) <= maximum && (!required || strings.TrimSpace(value) != "")
}

func validKey(value string) bool {
	if len(value) < 1 || len(value) > 96 {
		return false
	}
	for _, char := range value {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '_' || char == '-' || char == '.' {
			continue
		}
		return false
	}
	return true
}

func finiteUnit(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 && value <= 1
}
