package store

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/OmGuptaIND/config"
	"github.com/OmGuptaIND/pipeline"
)

// ErrPipelineAlreadyRegistered is returned when a pipeline ID is added while an
// entry (running, stopping or a finished tombstone) already occupies it.
var ErrPipelineAlreadyRegistered = errors.New("pipeline id is already registered")

var store *AppStore

type AppStore struct {
	mu        sync.RWMutex
	Pipelines map[string]*pipeline.Pipeline
}

// GetStore retrieves the store from the context, if ctx is nil or the context
// carries no store it falls back to the process-wide singleton so callers never
// receive a nil store.
func GetStore(ctx *context.Context) *AppStore {
	if ctx == nil {
		return NewStore()
	}

	ctxStore, _ := (*ctx).Value(config.StoreKey).(*AppStore)

	if ctxStore != nil {
		return ctxStore
	}

	return NewStore()
}

// NewStore creates a new store.
func NewStore() *AppStore {
	if store != nil {
		return store
	}

	store = &AppStore{
		Pipelines: make(map[string]*pipeline.Pipeline),
	}

	return store
}

// AddPipeLine adds a recording to the store. It refuses to overwrite an
// existing entry so a new pipeline can never clobber one that is still
// running, being stopped, or retained as a finished tombstone.
func (s *AppStore) AddPipeLine(id string, p *pipeline.Pipeline) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.Pipelines[id]; exists {
		return fmt.Errorf("%w: %s", ErrPipelineAlreadyRegistered, id)
	}

	s.Pipelines[id] = p

	return nil
}

// GetPipeline retrieves a recording from the store.
func (s *AppStore) GetPipeline(id string) (*pipeline.Pipeline, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	r, ok := s.Pipelines[id]
	return r, ok
}

// RemovePipeline removes a recording from the store.
func (s *AppStore) RemovePipeline(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.Pipelines, id)
}

// ListPipelines lists all recordings in the store.
func (s *AppStore) ListPipelines() map[string]*pipeline.Pipeline {
	s.mu.RLock()
	defer s.mu.RUnlock()

	pipelines := make(map[string]*pipeline.Pipeline, len(s.Pipelines))
	for k, v := range s.Pipelines {
		pipelines[k] = v
	}

	return pipelines
}
