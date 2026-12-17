package main

import (
	"errors"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	firecrackerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime/firecracker.ee"
)

func TestRuntimeFactoryResolvesGeneral(t *testing.T) {
	errResolve := errors.New("resolve ran")
	resolve := func(*config.Config) (firecrackerruntime.Config, error) {
		return firecrackerruntime.Config{}, errResolve
	}
	_, err := runtimeFactory(resolve)(&config.Config{SandboxKinds: runnerruntime.Kinds{runnerruntime.KindGeneral: {}}})
	if !errors.Is(err, errResolve) {
		t.Fatalf("runtimeFactory() = %v, want the resolve error", err)
	}
}
