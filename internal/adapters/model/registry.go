// Package model owns startup composition of concrete model adapters. Runtime
// orchestration receives only the compiled SDK port; provider configuration
// and factory selection never leak into the application model control plane.
package model

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

var ErrFactoryRegistryInvalid = errors.New("Model Adapter Factory registry invalid")

type FactoryDescriptor struct {
	Key       string
	Version   string
	Providers []string
	Protocols []string
}

type AdapterFactory interface {
	DescribeModelAdapterFactory() FactoryDescriptor
	NewModelAdapter(ConversationModelConfig) (agentsdk.ConversationModel, error)
}

type factoryRegistration struct {
	descriptor FactoryDescriptor
	factory    AdapterFactory
}

// FactoryRegistry is immutable after construction. Selection is an exact
// provider/protocol lookup; there is deliberately no hidden fallback.
type FactoryRegistry struct {
	version string
	byRoute map[string]factoryRegistration
}

func NewFactoryRegistry(factories ...AdapterFactory) (*FactoryRegistry, error) {
	byRoute := make(map[string]factoryRegistration)
	descriptors := make([]FactoryDescriptor, 0, len(factories))
	for index, factory := range factories {
		if factory == nil {
			return nil, fmt.Errorf("%w: factory %d is nil", ErrFactoryRegistryInvalid, index)
		}
		descriptor, err := normalizeFactoryDescriptor(factory.DescribeModelAdapterFactory())
		if err != nil {
			return nil, fmt.Errorf("%w: factory %d: %w", ErrFactoryRegistryInvalid, index, err)
		}
		for _, providerKey := range descriptor.Providers {
			for _, protocol := range descriptor.Protocols {
				route := modelRoute(providerKey, protocol)
				if existing, duplicate := byRoute[route]; duplicate {
					return nil, fmt.Errorf("%w: route %s/%s is registered by both %s and %s", ErrFactoryRegistryInvalid, providerKey, protocol, existing.descriptor.Key, descriptor.Key)
				}
				byRoute[route] = factoryRegistration{descriptor: descriptor, factory: factory}
			}
		}
		descriptors = append(descriptors, descriptor)
	}
	if len(byRoute) == 0 {
		return nil, fmt.Errorf("%w: at least one factory route is required", ErrFactoryRegistryInvalid)
	}
	sort.Slice(descriptors, func(i, j int) bool { return descriptors[i].Key < descriptors[j].Key })
	parts := make([]string, 0, len(descriptors))
	for _, descriptor := range descriptors {
		parts = append(parts, descriptor.Key+"@"+descriptor.Version+":"+strings.Join(descriptor.Providers, ",")+":"+strings.Join(descriptor.Protocols, ","))
	}
	return &FactoryRegistry{version: strings.Join(parts, "|"), byRoute: byRoute}, nil
}

func (registry *FactoryRegistry) Version() string {
	if registry == nil {
		return ""
	}
	return registry.version
}

func (registry *FactoryRegistry) NewModelAdapter(config ConversationModelConfig) (agentsdk.ConversationModel, error) {
	if registry == nil {
		return nil, fmt.Errorf("%w: registry is nil", ErrFactoryRegistryInvalid)
	}
	providerKey := strings.ToLower(strings.TrimSpace(config.Provider))
	protocol := strings.ToLower(strings.TrimSpace(config.Protocol))
	if providerKey == "" {
		providerKey = ConversationProviderCompatible
	}
	if protocol == "" {
		protocol = ConversationProtocolChat
	}
	registration, ok := registry.byRoute[modelRoute(providerKey, protocol)]
	if !ok {
		return nil, fmt.Errorf("%w: no factory for provider %q protocol %q", ErrFactoryRegistryInvalid, providerKey, protocol)
	}
	model, err := registration.factory.NewModelAdapter(config)
	if err != nil {
		return nil, fmt.Errorf("create Model adapter with factory %s@%s: %w", registration.descriptor.Key, registration.descriptor.Version, err)
	}
	if model == nil {
		return nil, fmt.Errorf("%w: factory %s returned a nil adapter", ErrFactoryRegistryInvalid, registration.descriptor.Key)
	}
	return model, nil
}

func normalizeFactoryDescriptor(descriptor FactoryDescriptor) (FactoryDescriptor, error) {
	descriptor.Key = strings.TrimSpace(descriptor.Key)
	descriptor.Version = strings.TrimSpace(descriptor.Version)
	if descriptor.Key == "" || descriptor.Version == "" || len(descriptor.Key) > 96 || len(descriptor.Version) > 96 {
		return FactoryDescriptor{}, fmt.Errorf("factory identity is invalid")
	}
	providers, err := normalizeFactoryValues(descriptor.Providers)
	if err != nil {
		return FactoryDescriptor{}, fmt.Errorf("providers: %w", err)
	}
	protocols, err := normalizeFactoryValues(descriptor.Protocols)
	if err != nil {
		return FactoryDescriptor{}, fmt.Errorf("protocols: %w", err)
	}
	descriptor.Providers, descriptor.Protocols = providers, protocols
	return descriptor, nil
}

func normalizeFactoryValues(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, fmt.Errorf("at least one value is required")
	}
	out := make([]string, len(values))
	seen := make(map[string]bool, len(values))
	for index, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" || len(value) > 96 || seen[value] {
			return nil, fmt.Errorf("value %d is invalid or duplicated", index)
		}
		seen[value], out[index] = true, value
	}
	sort.Strings(out)
	return out, nil
}

func modelRoute(providerKey, protocol string) string { return providerKey + "\x00" + protocol }

type HTTPFactory struct{}

func NewHTTPFactory() HTTPFactory { return HTTPFactory{} }

func (HTTPFactory) DescribeModelAdapterFactory() FactoryDescriptor {
	return FactoryDescriptor{
		Key: "domainry-http-conversation-model", Version: "1",
		Providers: []string{ConversationProviderCompatible, ConversationProviderGateway},
		Protocols: []string{ConversationProtocolChat, ConversationProtocolMessages, ConversationProtocolResponses},
	}
}

func (HTTPFactory) NewModelAdapter(config ConversationModelConfig) (agentsdk.ConversationModel, error) {
	return NewConversationModel(config)
}
