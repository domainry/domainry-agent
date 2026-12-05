package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var ErrPreparedEffectInvalid = errors.New("prepared effect invalid")

const maxEffectBoundaryBytes = 16 << 20

type EffectResourcePool string
type EffectFilesystemPolicy string
type EffectNetworkPolicy string

const (
	EffectResourcePoolModel       EffectResourcePool = "model"
	EffectResourcePoolReadTool    EffectResourcePool = "read_tool"
	EffectResourcePoolWriteTool   EffectResourcePool = "write_tool"
	EffectResourcePoolCode        EffectResourcePool = "code"
	EffectResourcePoolInteraction EffectResourcePool = "interaction"

	EffectFilesystemNone   EffectFilesystemPolicy = "none"
	EffectFilesystemScoped EffectFilesystemPolicy = "tenant_scoped"

	EffectNetworkNone               EffectNetworkPolicy = "none"
	EffectNetworkConfiguredEndpoint EffectNetworkPolicy = "configured_endpoint"
	EffectNetworkHostPolicy         EffectNetworkPolicy = "host_policy"
)

func (pool EffectResourcePool) Valid() bool {
	switch pool {
	case EffectResourcePoolModel, EffectResourcePoolReadTool, EffectResourcePoolWriteTool, EffectResourcePoolCode, EffectResourcePoolInteraction:
		return true
	default:
		return false
	}
}

func (policy EffectFilesystemPolicy) Valid() bool {
	return policy == EffectFilesystemNone || policy == EffectFilesystemScoped
}

func (policy EffectNetworkPolicy) Valid() bool {
	return policy == EffectNetworkNone || policy == EffectNetworkConfiguredEndpoint || policy == EffectNetworkHostPolicy
}

type EffectExecutionBoundarySpec struct {
	ResourcePool, ResourceClass                                        string
	TimeoutMilliseconds                                                int64
	MaxInputBytes, MaxAuthorizationBytes, MaxPlanBytes, MaxResultBytes int
	CPUTimeMilliseconds, MemoryBytes                                   int64
	FilesystemPolicy                                                   EffectFilesystemPolicy
	NetworkPolicy                                                      EffectNetworkPolicy
}

type effectExecutionBoundaryWire struct {
	ResourcePool          EffectResourcePool     `json:"resource_pool"`
	ResourceClass         string                 `json:"resource_class"`
	TimeoutMilliseconds   int64                  `json:"timeout_ms"`
	MaxInputBytes         int                    `json:"max_input_bytes"`
	MaxAuthorizationBytes int                    `json:"max_authorization_bytes"`
	MaxPlanBytes          int                    `json:"max_plan_bytes"`
	MaxResultBytes        int                    `json:"max_result_bytes"`
	CPUTimeMilliseconds   int64                  `json:"cpu_time_ms"`
	MemoryBytes           int64                  `json:"memory_bytes"`
	FilesystemPolicy      EffectFilesystemPolicy `json:"filesystem_policy"`
	NetworkPolicy         EffectNetworkPolicy    `json:"network_policy"`
}

// EffectExecutionBoundary is immutable control-plane data compiled with a
// Handler. Query, admission, timeout and recovery code must use these explicit
// facts instead of decoding product payload JSON or asking a Handler to choose
// its own limits at execution time.
type EffectExecutionBoundary struct {
	resourcePool          EffectResourcePool
	resourceClass         string
	timeoutMilliseconds   int64
	maxInputBytes         int
	maxAuthorizationBytes int
	maxPlanBytes          int
	maxResultBytes        int
	cpuTimeMilliseconds   int64
	memoryBytes           int64
	filesystemPolicy      EffectFilesystemPolicy
	networkPolicy         EffectNetworkPolicy
}

func NewEffectExecutionBoundary(spec EffectExecutionBoundarySpec) (EffectExecutionBoundary, error) {
	value := EffectExecutionBoundary{
		resourcePool: EffectResourcePool(strings.TrimSpace(spec.ResourcePool)), resourceClass: strings.TrimSpace(spec.ResourceClass),
		timeoutMilliseconds: spec.TimeoutMilliseconds, maxInputBytes: spec.MaxInputBytes,
		maxAuthorizationBytes: spec.MaxAuthorizationBytes, maxPlanBytes: spec.MaxPlanBytes, maxResultBytes: spec.MaxResultBytes,
		cpuTimeMilliseconds: spec.CPUTimeMilliseconds, memoryBytes: spec.MemoryBytes,
		filesystemPolicy: spec.FilesystemPolicy, networkPolicy: spec.NetworkPolicy,
	}
	if !value.Valid() {
		return EffectExecutionBoundary{}, ErrPreparedEffectInvalid
	}
	return value, nil
}

func (value EffectExecutionBoundary) ResourcePool() EffectResourcePool { return value.resourcePool }
func (value EffectExecutionBoundary) ResourceClass() string            { return value.resourceClass }
func (value EffectExecutionBoundary) TimeoutMilliseconds() int64       { return value.timeoutMilliseconds }
func (value EffectExecutionBoundary) MaxInputBytes() int               { return value.maxInputBytes }
func (value EffectExecutionBoundary) MaxAuthorizationBytes() int       { return value.maxAuthorizationBytes }
func (value EffectExecutionBoundary) MaxPlanBytes() int                { return value.maxPlanBytes }
func (value EffectExecutionBoundary) MaxResultBytes() int              { return value.maxResultBytes }
func (value EffectExecutionBoundary) CPUTimeMilliseconds() int64       { return value.cpuTimeMilliseconds }
func (value EffectExecutionBoundary) MemoryBytes() int64               { return value.memoryBytes }
func (value EffectExecutionBoundary) FilesystemPolicy() EffectFilesystemPolicy {
	return value.filesystemPolicy
}
func (value EffectExecutionBoundary) NetworkPolicy() EffectNetworkPolicy { return value.networkPolicy }

func (value EffectExecutionBoundary) Equal(other EffectExecutionBoundary) bool {
	return value == other
}

func (value EffectExecutionBoundary) Valid() bool {
	if !value.resourcePool.Valid() || !stableSnapshotText(value.resourceClass, 128) || value.timeoutMilliseconds < 1 || value.timeoutMilliseconds > 24*60*60*1000 ||
		value.maxInputBytes < 1 || value.maxInputBytes > maxEffectBoundaryBytes || value.maxAuthorizationBytes < 1 || value.maxAuthorizationBytes > maxEffectBoundaryBytes ||
		value.maxPlanBytes < 1 || value.maxPlanBytes > maxEffectBoundaryBytes || value.maxResultBytes < 1 || value.maxResultBytes > maxEffectBoundaryBytes ||
		!value.filesystemPolicy.Valid() || !value.networkPolicy.Valid() {
		return false
	}
	if value.resourcePool == EffectResourcePoolCode {
		return value.cpuTimeMilliseconds > 0 && value.cpuTimeMilliseconds <= value.timeoutMilliseconds && value.memoryBytes >= 16<<20 && value.memoryBytes <= 8<<30
	}
	return value.cpuTimeMilliseconds == 0 && value.memoryBytes == 0 && value.filesystemPolicy == EffectFilesystemNone
}

func (value EffectExecutionBoundary) MarshalJSON() ([]byte, error) {
	if !value.Valid() {
		return nil, ErrPreparedEffectInvalid
	}
	return json.Marshal(effectExecutionBoundaryWire{
		ResourcePool: value.resourcePool, ResourceClass: value.resourceClass, TimeoutMilliseconds: value.timeoutMilliseconds,
		MaxInputBytes: value.maxInputBytes, MaxAuthorizationBytes: value.maxAuthorizationBytes, MaxPlanBytes: value.maxPlanBytes, MaxResultBytes: value.maxResultBytes,
		CPUTimeMilliseconds: value.cpuTimeMilliseconds, MemoryBytes: value.memoryBytes, FilesystemPolicy: value.filesystemPolicy, NetworkPolicy: value.networkPolicy,
	})
}

func (value *EffectExecutionBoundary) UnmarshalJSON(raw []byte) error {
	if value == nil {
		return ErrPreparedEffectInvalid
	}
	var wire effectExecutionBoundaryWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode execution boundary: %w", ErrPreparedEffectInvalid, err)
	}
	decoded, err := NewEffectExecutionBoundary(EffectExecutionBoundarySpec{
		ResourcePool: string(wire.ResourcePool), ResourceClass: wire.ResourceClass, TimeoutMilliseconds: wire.TimeoutMilliseconds,
		MaxInputBytes: wire.MaxInputBytes, MaxAuthorizationBytes: wire.MaxAuthorizationBytes, MaxPlanBytes: wire.MaxPlanBytes, MaxResultBytes: wire.MaxResultBytes,
		CPUTimeMilliseconds: wire.CPUTimeMilliseconds, MemoryBytes: wire.MemoryBytes, FilesystemPolicy: wire.FilesystemPolicy, NetworkPolicy: wire.NetworkPolicy,
	})
	if err != nil {
		return err
	}
	*value = decoded
	return nil
}

type preparedEffectWire struct {
	Request          EffectRequest           `json:"request"`
	DescriptorDigest Digest                  `json:"descriptor_digest"`
	Boundary         EffectExecutionBoundary `json:"execution_boundary"`
	Authorization    InputSnapshot           `json:"authorization"`
	Plan             InputSnapshot           `json:"plan"`
}

// PreparedEffect is the immutable, side-effect-free output of a Handler's
// Prepare phase. Runtime must commit it with the Dispatch Decision before any
// external Execute call may begin.
type PreparedEffect struct {
	request          EffectRequest
	descriptorDigest Digest
	boundary         EffectExecutionBoundary
	authorization    InputSnapshot
	plan             InputSnapshot
}

func NewPreparedEffect(request EffectRequest, descriptorDigest Digest, authorization, plan InputSnapshot) (PreparedEffect, error) {
	boundary, err := defaultEffectExecutionBoundary(request)
	if err != nil {
		return PreparedEffect{}, err
	}
	return NewPreparedEffectWithBoundary(request, descriptorDigest, boundary, authorization, plan)
}

func NewPreparedEffectWithBoundary(request EffectRequest, descriptorDigest Digest, boundary EffectExecutionBoundary, authorization, plan InputSnapshot) (PreparedEffect, error) {
	value := PreparedEffect{
		request: request.Clone(), descriptorDigest: descriptorDigest,
		boundary:      boundary,
		authorization: authorization.Clone(), plan: plan.Clone(),
	}
	if !value.Valid() {
		return PreparedEffect{}, ErrPreparedEffectInvalid
	}
	return value, nil
}

func (effect PreparedEffect) Request() EffectRequest                     { return effect.request.Clone() }
func (effect PreparedEffect) DescriptorDigest() Digest                   { return effect.descriptorDigest }
func (effect PreparedEffect) ExecutionBoundary() EffectExecutionBoundary { return effect.boundary }
func (effect PreparedEffect) Authorization() InputSnapshot               { return effect.authorization.Clone() }
func (effect PreparedEffect) Plan() InputSnapshot                        { return effect.plan.Clone() }

func (effect PreparedEffect) Valid() bool {
	return effect.request.Valid() && effect.descriptorDigest.Valid() && effect.boundary.Valid() && effect.authorization.Valid() && effect.plan.Valid()
}

func (effect PreparedEffect) Matches(request EffectRequest) bool {
	return effect.Valid() && request.Valid() && effect.request.Equal(request)
}

func (effect PreparedEffect) Clone() PreparedEffect {
	effect.request = effect.request.Clone()
	effect.authorization = effect.authorization.Clone()
	effect.plan = effect.plan.Clone()
	return effect
}

func (effect PreparedEffect) MarshalJSON() ([]byte, error) {
	if !effect.Valid() {
		return nil, ErrPreparedEffectInvalid
	}
	return json.Marshal(preparedEffectWire{
		Request: effect.Request(), DescriptorDigest: effect.descriptorDigest,
		Boundary:      effect.boundary,
		Authorization: effect.Authorization(), Plan: effect.Plan(),
	})
}

func (effect *PreparedEffect) UnmarshalJSON(raw []byte) error {
	if effect == nil {
		return ErrPreparedEffectInvalid
	}
	var wire preparedEffectWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrPreparedEffectInvalid, err)
	}
	value, err := NewPreparedEffectWithBoundary(wire.Request, wire.DescriptorDigest, wire.Boundary, wire.Authorization, wire.Plan)
	if err != nil {
		return err
	}
	*effect = value
	return nil
}

func defaultEffectExecutionBoundary(request EffectRequest) (EffectExecutionBoundary, error) {
	pool, network := EffectResourcePoolReadTool, EffectNetworkHostPolicy
	switch request.Kind {
	case EffectKindModel:
		pool, network = EffectResourcePoolModel, EffectNetworkConfiguredEndpoint
	case EffectKindCode:
		pool, network = EffectResourcePoolCode, EffectNetworkNone
	case EffectKindInteraction, EffectKindConfirmation:
		pool, network = EffectResourcePoolInteraction, EffectNetworkNone
	}
	spec := EffectExecutionBoundarySpec{
		ResourcePool: string(pool), ResourceClass: request.HandlerKey, TimeoutMilliseconds: 30_000,
		MaxInputBytes: maxEffectBoundaryBytes, MaxAuthorizationBytes: maxEffectBoundaryBytes, MaxPlanBytes: maxEffectBoundaryBytes, MaxResultBytes: maxEffectBoundaryBytes,
		FilesystemPolicy: EffectFilesystemNone, NetworkPolicy: network,
	}
	if pool == EffectResourcePoolCode {
		spec.CPUTimeMilliseconds, spec.MemoryBytes = spec.TimeoutMilliseconds, 256<<20
	}
	return NewEffectExecutionBoundary(spec)
}

func clonePreparedEffects(values []PreparedEffect) []PreparedEffect {
	if len(values) == 0 {
		return nil
	}
	cloned := make([]PreparedEffect, len(values))
	for index, value := range values {
		cloned[index] = value.Clone()
	}
	return cloned
}
