package main

import (
	"errors"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
	firecrackerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime/firecracker.ee"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

func TestRuntimeFactoryRefusesCodeBeforeResolve(t *testing.T) {
	for _, kinds := range []sandboxkind.Set{
		{sandboxkind.Code: {}},
		{sandboxkind.General: {}, sandboxkind.Code: {}},
	} {
		t.Run(kinds.String(), func(t *testing.T) {
			resolve := func(*config.Config) (firecrackerruntime.Config, error) {
				t.Fatal("ResolveConfig ran for a configuration with code sandboxes")
				return firecrackerruntime.Config{}, nil
			}
			if _, err := runtimeFactory(resolve)(&config.Config{SandboxKinds: kinds}); err == nil {
				t.Fatal("runtimeFactory() accepted code sandboxes")
			}
		})
	}
}

func TestRuntimeFactoryResolvesGeneral(t *testing.T) {
	errResolve := errors.New("resolve ran")
	resolve := func(*config.Config) (firecrackerruntime.Config, error) {
		return firecrackerruntime.Config{}, errResolve
	}
	_, err := runtimeFactory(resolve)(&config.Config{SandboxKinds: sandboxkind.Set{sandboxkind.General: {}}})
	if !errors.Is(err, errResolve) {
		t.Fatalf("runtimeFactory() = %v, want the resolve error", err)
	}
}
