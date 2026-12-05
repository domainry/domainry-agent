package model

import (
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type factoryFixture struct{ descriptor FactoryDescriptor }

func (fixture factoryFixture) DescribeModelAdapterFactory() FactoryDescriptor {
	return fixture.descriptor
}
func (factoryFixture) NewModelAdapter(ConversationModelConfig) (agentsdk.ConversationModel, error) {
	return nil, errors.New("fixture factory invoked")
}

func TestFactoryRegistryRejectsDuplicateRoutes(t *testing.T) {
	first := factoryFixture{descriptor: FactoryDescriptor{Key: "first", Version: "1", Providers: []string{"provider"}, Protocols: []string{"protocol"}}}
	second := factoryFixture{descriptor: FactoryDescriptor{Key: "second", Version: "1", Providers: []string{"provider"}, Protocols: []string{"protocol"}}}
	if _, err := NewFactoryRegistry(first, second); !errors.Is(err, ErrFactoryRegistryInvalid) {
		t.Fatalf("duplicate Model factory route was accepted: %v", err)
	}
}

func TestFactoryRegistryHasNoImplicitRouteFallback(t *testing.T) {
	registry, err := NewFactoryRegistry(NewHTTPFactory())
	if err != nil {
		t.Fatal(err)
	}
	_, err = registry.NewModelAdapter(ConversationModelConfig{Provider: "unknown", Protocol: ConversationProtocolChat})
	if !errors.Is(err, ErrFactoryRegistryInvalid) {
		t.Fatalf("unknown provider used an implicit fallback: %v", err)
	}
}
