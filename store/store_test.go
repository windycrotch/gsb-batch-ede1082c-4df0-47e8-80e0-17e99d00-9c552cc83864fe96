package store

import (
	"context"
	"testing"

	"github.com/OmGuptaIND/config"
	"github.com/OmGuptaIND/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newStoreWithPipeline(t *testing.T, id string) (*AppStore, *pipeline.Pipeline) {
	t.Helper()

	s := &AppStore{Pipelines: make(map[string]*pipeline.Pipeline)}

	ctx := context.WithValue(context.Background(), config.StoreKey, s)

	p, err := pipeline.NewPipeline(ctx, &pipeline.NewPipelineOptions{RecordUrl: "https://example.com"})
	require.NoError(t, err)

	require.NoError(t, s.AddPipeLine(id, p))

	return s, p
}

// TestAddPipeLineRejectsOverwrite: a second pipeline with the same ID must not
// replace an entry that is still present (running, stopping or tombstoned).
func TestAddPipeLineRejectsOverwrite(t *testing.T) {
	id := "pipeline_keep"
	s, existing := newStoreWithPipeline(t, id)

	other, err := pipeline.NewPipeline(context.Background(), &pipeline.NewPipelineOptions{RecordUrl: "https://other.example.com"})
	require.NoError(t, err)

	err = s.AddPipeLine(id, other)
	require.ErrorIs(t, err, ErrPipelineAlreadyRegistered)

	got, ok := s.GetPipeline(id)
	require.True(t, ok)
	assert.Same(t, existing, got, "the original pipeline must remain registered")
}

// TestGetPipelineMissing: an unknown ID reports not found.
func TestGetPipelineMissing(t *testing.T) {
	s := &AppStore{Pipelines: make(map[string]*pipeline.Pipeline)}

	_, ok := s.GetPipeline("pipeline_missing")
	assert.False(t, ok)
}

// TestGetStoreFallsBackToSingleton: a context without a store still resolves to
// a usable singleton instead of nil, so callers cannot hit a nil map write.
func TestGetStoreFallsBackToSingleton(t *testing.T) {
	ctx := context.Background()

	s := GetStore(&ctx)
	require.NotNil(t, s)

	assert.Same(t, s, GetStore(&ctx))
}
