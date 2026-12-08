package providerext

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
)

// MaxRegisteredExtensions bounds the number of declarative provider extensions
// that can be simultaneously registered in a Registry.
const MaxRegisteredExtensions = 16

// ErrRegistryFull is returned when Register attempts to add a new extension
// while the registry already holds MaxRegisteredExtensions entries.
var ErrRegistryFull = errors.New("provider extension registry capacity reached")

// ManifestSummary exposes public, secret-safe metadata for a validated provider extension.
// ConfiguredSecrets contains only declared secret slot names that have non-empty values;
// secret values are never stored in or serialized from ManifestSummary.
type ManifestSummary struct {
	ID                 string       `json:"id"`
	Name               string       `json:"name"`
	Version            string       `json:"version"`
	Kind               ProviderKind `json:"kind"`
	AllowedHosts       []string     `json:"allowed_hosts"`
	RateLimitPerSecond float64      `json:"rate_limit_per_second"`
	DeclaredSecrets    []string     `json:"declared_secrets,omitempty"`
	ConfiguredSecrets  []string     `json:"configured_secrets"`
	HasSearch          bool         `json:"has_search"`
	HasDetail          bool         `json:"has_detail"`
}

func (s ManifestSummary) clone() ManifestSummary {
	cp := s
	cp.AllowedHosts = make([]string, len(s.AllowedHosts))
	copy(cp.AllowedHosts, s.AllowedHosts)
	if len(s.DeclaredSecrets) > 0 {
		cp.DeclaredSecrets = make([]string, len(s.DeclaredSecrets))
		copy(cp.DeclaredSecrets, s.DeclaredSecrets)
	} else {
		cp.DeclaredSecrets = nil
	}
	cp.ConfiguredSecrets = make([]string, len(s.ConfiguredSecrets))
	copy(cp.ConfiguredSecrets, s.ConfiguredSecrets)
	return cp
}

// SummarizeManifest builds a secret-safe ManifestSummary from a validated Manifest
// and optional secret bindings. Only declared secret slot names with non-empty values
// appear in ConfiguredSecrets; secret values are never exposed.
func SummarizeManifest(m Manifest, secrets map[string]string) ManifestSummary {
	allowedHosts := make([]string, len(m.AllowedHosts))
	copy(allowedHosts, m.AllowedHosts)

	var declared []string
	if len(m.Secrets) > 0 {
		declared = make([]string, len(m.Secrets))
		copy(declared, m.Secrets)
		sort.Strings(declared)
	}

	configured := make([]string, 0, len(m.Secrets))
	for _, name := range m.Secrets {
		if val, ok := secrets[name]; ok && val != "" {
			configured = append(configured, name)
		}
	}
	sort.Strings(configured)

	return ManifestSummary{
		ID:                 m.ID,
		Name:               m.Name,
		Version:            m.Version,
		Kind:               m.Kind,
		AllowedHosts:       allowedHosts,
		RateLimitPerSecond: m.RateLimitPerSecond,
		DeclaredSecrets:    declared,
		ConfiguredSecrets:  configured,
		HasSearch:          m.Search != nil,
		HasDetail:          m.Detail != nil,
	}
}

// ExtensionSearchResult holds the search records or error produced by a single
// registered provider extension during Registry.SearchAll.
type ExtensionSearchResult struct {
	ExtensionID   string           `json:"extension_id"`
	ExtensionName string           `json:"extension_name"`
	Records       []MetadataRecord `json:"records,omitempty"`
	Err           error            `json:"-"`
}

type registryEntry struct {
	engine  *Engine
	summary ManifestSummary
}

// Registry maintains a bounded, concurrency-safe collection of sandboxed
// declarative provider engines keyed by Manifest.ID.
type Registry struct {
	mu      sync.RWMutex
	entries map[string]registryEntry
}

// NewRegistry returns an empty Registry ready for concurrent use.
func NewRegistry() *Registry {
	return &Registry{
		entries: make(map[string]registryEntry),
	}
}

// Register parses and validates rawManifest, constructs an SSRF-hardened Engine,
// and stores it under Manifest.ID. Existing IDs are updated in-place; inserting a
// new ID when MaxRegisteredExtensions are already registered returns ErrRegistryFull.
func (r *Registry) Register(rawManifest []byte, secrets map[string]string) (ManifestSummary, error) {
	return r.registerWithOptions(rawManifest, secrets, engineOptions{})
}

func (r *Registry) registerWithOptions(rawManifest []byte, secrets map[string]string, opts engineOptions) (ManifestSummary, error) {
	manifest, err := ParseManifest(rawManifest)
	if err != nil {
		return ManifestSummary{}, err
	}
	engine, err := newEngineWithOptions(manifest, secrets, opts)
	if err != nil {
		return ManifestSummary{}, err
	}
	summary := SummarizeManifest(manifest, engine.secrets)

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = make(map[string]registryEntry)
	}
	if _, exists := r.entries[manifest.ID]; !exists && len(r.entries) >= MaxRegisteredExtensions {
		return ManifestSummary{}, ErrRegistryFull
	}
	r.entries[manifest.ID] = registryEntry{
		engine:  engine,
		summary: summary,
	}
	return summary.clone(), nil
}

// Remove deletes the extension identified by id and reports whether one existed.
func (r *Registry) Remove(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.entries[id]; !ok {
		return false
	}
	delete(r.entries, id)
	return true
}

// Get looks up a registered Engine by Manifest.ID.
func (r *Registry) Get(id string) (*Engine, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.entries[id]
	if !ok {
		return nil, false
	}
	return entry.engine, true
}

// List returns secret-safe summaries for all registered extensions sorted deterministically by ID.
func (r *Registry) List() []ManifestSummary {
	r.mu.RLock()
	out := make([]ManifestSummary, 0, len(r.entries))
	for _, entry := range r.entries {
		out = append(out, entry.summary.clone())
	}
	r.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

// SearchAll queries all registered extensions matching kind that define a Search endpoint.
// An empty kind matches all registered provider kinds. Results are returned sorted
// deterministically by ExtensionID; per-extension failures are captured in each result's Err.
func (r *Registry) SearchAll(ctx context.Context, kind ProviderKind, req SearchRequest) ([]ExtensionSearchResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if hasControlChar(req.Query) || hasControlChar(req.Language) {
		return nil, ErrInvalidInput
	}
	query := strings.TrimSpace(req.Query)
	if query == "" || len(query) > maxQueryInputLength {
		return nil, ErrInvalidInput
	}
	if req.Year < 0 || req.Year > 9999 {
		return nil, ErrInvalidInput
	}
	if len(strings.TrimSpace(req.Language)) > maxLangInputLength {
		return nil, ErrInvalidInput
	}

	r.mu.RLock()
	targets := make([]registryEntry, 0, len(r.entries))
	for _, entry := range r.entries {
		if !entry.summary.HasSearch {
			continue
		}
		if kind != "" && entry.summary.Kind != kind {
			continue
		}
		targets = append(targets, entry)
	}
	r.mu.RUnlock()

	if len(targets) == 0 {
		return nil, nil
	}

	sort.Slice(targets, func(i, j int) bool {
		return targets[i].summary.ID < targets[j].summary.ID
	})

	results := make([]ExtensionSearchResult, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Add(1)
		go func(idx int, ent registryEntry) {
			defer wg.Done()
			records, err := ent.engine.Search(ctx, req)
			results[idx] = ExtensionSearchResult{
				ExtensionID:   ent.summary.ID,
				ExtensionName: ent.summary.Name,
				Records:       records,
				Err:           err,
			}
		}(i, target)
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return results, err
	}
	return results, nil
}
