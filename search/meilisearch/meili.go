package meilisearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/go-sphere/sphere/search"
	"github.com/meilisearch/meilisearch-go"
)

// Config holds the configuration parameters for connecting to Meilisearch server.
type Config struct {
	Host   string `json:"host" yaml:"host"`       // Meilisearch server host URL
	APIKey string `json:"api_key" yaml:"api_key"` // API key for authentication
}

// ServiceManager wraps the Meilisearch client shared by every Searcher built
// from it. Create it with NewServiceManager; it is safe to share. Call Close
// when done to close idle HTTP connections held by the underlying client.
type ServiceManager struct {
	service meilisearch.ServiceManager
}

// NewServiceManager creates a new ServiceManager instance with the given configuration.
// It currently never returns an error.
// It only builds the Meilisearch client; the connection is established lazily, so connectivity
// errors surface when the service is actually used rather than at construction time. Callers that
// need an eager readiness check should perform it explicitly after construction.
func NewServiceManager(conf Config) (*ServiceManager, error) {
	client := meilisearch.New(conf.Host, meilisearch.WithAPIKey(conf.APIKey))
	return &ServiceManager{
		service: client,
	}, nil
}

// Close closes idle HTTP connections held by the underlying Meilisearch client.
// Calling Close on a nil ServiceManager is a no-op.
func (m *ServiceManager) Close() error {
	if m != nil && m.service != nil {
		m.service.Close()
	}
	return nil
}

// Searcher implements the search.Searcher interface for Meilisearch backend.
// It provides type-safe search operations for documents of type T, which are
// encoded to and decoded from JSON. Create it with NewSearcher. A Searcher is
// safe for concurrent use.
type Searcher[T any] struct {
	service    *ServiceManager
	indexName  string
	primaryKey *string
}

// NewSearcher creates a new Searcher instance for the specified index and document type.
// The primaryKey parameter is optional and can be nil, in which case
// Meilisearch infers the primary key on the first Index call. NewSearcher does
// not contact the server or create the index; Meilisearch creates a missing
// index when documents are first added. It returns an error when service is
// nil or was not built by NewServiceManager.
func NewSearcher[T any](service *ServiceManager, indexName string, primaryKey *string) (*Searcher[T], error) {
	if service == nil || service.service == nil {
		return nil, errors.New("meilisearch: nil service manager")
	}
	return &Searcher[T]{
		service:    service,
		indexName:  indexName,
		primaryKey: primaryKey,
	}, nil
}

// index returns a fresh handle per call: meilisearch-go writes the primary key
// onto the handle on every add, so a shared handle races under concurrent use.
func (s *Searcher[T]) index() meilisearch.IndexManager {
	return s.service.service.Index(s.indexName)
}

// PrimaryKey is a helper function that converts a string to a pointer.
// It returns nil if the value is empty, otherwise returns a pointer to the string.
func PrimaryKey(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// Index adds or replaces documents and waits for the Meilisearch task
// (WaitForTask with the client's default poll interval). It is not fire-and-forget. A task that
// ends failed or canceled is returned as an error. If ctx ends while waiting,
// the ctx error is returned but the task may still complete on the server.
// Calling Index with no documents is a no-op and returns ctx.Err() without contacting the server.
func (s *Searcher[T]) Index(ctx context.Context, docs ...T) error {
	if len(docs) == 0 {
		return ctx.Err()
	}
	task, err := s.index().AddDocuments(ctx, docs, &meilisearch.DocumentOptions{
		PrimaryKey: s.primaryKey,
	})
	if err != nil {
		return err
	}
	result, err := s.service.service.WaitForTask(ctx, task.TaskUID, 0)
	if err != nil {
		return err
	}
	return taskError(result)
}

// Delete removes documents by ID and waits for the Meilisearch task
// (WaitForTask with the client's default poll interval). It is not fire-and-forget. Unknown IDs
// are not an error. Task failure and ctx behavior match Index.
// Calling Delete with no IDs is a no-op and returns ctx.Err() without contacting the server.
func (s *Searcher[T]) Delete(ctx context.Context, ids ...string) error {
	if len(ids) == 0 {
		return ctx.Err()
	}
	task, err := s.index().DeleteDocuments(ctx, ids, &meilisearch.DocumentOptions{})
	if err != nil {
		return err
	}
	result, err := s.service.service.WaitForTask(ctx, task.TaskUID, 0)
	if err != nil {
		return err
	}
	return taskError(result)
}

// taskError inspects a finished task and returns an error when the task did not
// succeed. WaitForTask returns (task, nil) even for failed/canceled
// terminal states, so callers must check the task status explicitly.
func taskError(task *meilisearch.Task) error {
	if task == nil || task.Status == meilisearch.TaskStatusSucceeded {
		return nil
	}
	if msg := task.Error.Message; msg != "" {
		return fmt.Errorf("meilisearch: task %d %s: %s (%s)", task.TaskUID, task.Status, msg, task.Error.Code)
	}
	return fmt.Errorf("meilisearch: task %d %s", task.TaskUID, task.Status)
}

// Search runs a query against the index. Result.Total is EstimatedTotalHits,
// not TotalHits. Filter is a passthrough Meilisearch DSL string. A zero Limit
// uses Meilisearch's default (20). Hits is nil when nothing matches. Hits are
// decoded with encoding/json, so T may be any type json.Unmarshal accepts; a
// hit that cannot be decoded into T fails the whole call.
func (s *Searcher[T]) Search(ctx context.Context, params search.Params) (search.Result[T], error) {
	req := &meilisearch.SearchRequest{
		Offset: int64(params.Offset),
		Limit:  int64(params.Limit),
	}
	// Filter is an interface field: an empty string is still non-nil and would
	// be sent as "filter": "".
	if params.Filter != "" {
		req.Filter = params.Filter
	}
	// The typed Search decodes hits with a reflection walker that takes only
	// structs and maps and bypasses T's own UnmarshalJSON, so decode the raw
	// response instead.
	raw, err := s.index().SearchRaw(ctx, params.Query, req)
	if err != nil {
		return search.Result[T]{}, err
	}
	var resp struct {
		Hits               []T   `json:"hits"`
		EstimatedTotalHits int64 `json:"estimatedTotalHits"`
		Offset             int64 `json:"offset"`
		Limit              int64 `json:"limit"`
		ProcessingTimeMs   int64 `json:"processingTimeMs"`
	}
	if err := json.Unmarshal(*raw, &resp); err != nil {
		return search.Result[T]{}, fmt.Errorf("meilisearch: decode search response: %w", err)
	}
	hits := resp.Hits
	if len(hits) == 0 {
		hits = nil
	}
	return search.Result[T]{
		Hits:       hits,
		Total:      resp.EstimatedTotalHits,
		Offset:     int(resp.Offset),
		Limit:      int(resp.Limit),
		Processing: resp.ProcessingTimeMs,
	}, nil
}
