package engine

import (
	"context"
	"fmt"

	"github.com/sean1588/herdr-orchestrator/internal/source"
	"github.com/sean1588/herdr-orchestrator/internal/store"
)

func (e *Engine) sourceItem(ctx context.Context, task *store.Task) (*source.Item, error) {
	item, err := e.source.Get(ctx, task.Key)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, fmt.Errorf("source returned no item for %q", task.Key)
	}
	if item.Key != task.Key {
		return nil, fmt.Errorf("source returned key %q for %q", item.Key, task.Key)
	}
	return item, nil
}

func (e *Engine) acknowledge(ctx context.Context, task *store.Task) error {
	return e.source.Acknowledge(ctx, task.Key, source.Selector{"label": e.wf.SourceLabel()})
}

func (e *Engine) completeSource(ctx context.Context, task *store.Task, comment string) error {
	return e.source.Complete(ctx, task.Key, comment)
}
