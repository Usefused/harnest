// File cache_and_remote.go implements a TTL SkillCache and HTTP/file contract.SkillSource loaders.
package skills

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

const defaultRemoteMaxBytes = 2 * 1024 * 1024

// cacheEntry stores a value alongside its expiry timestamp.
type cacheEntry[T any] struct {
	value     T
	expiresAt time.Time
}

// SkillCache wraps a contract.SkillSource with thread-safe TTL caching for pages, documents, and resources.
type SkillCache struct {
	source    contract.SkillSource
	ttl       time.Duration
	now       func() time.Time
	mu        sync.RWMutex
	pages     map[string]cacheEntry[contract.SkillPage]
	docs      map[string]cacheEntry[contract.SkillDocument]
	resources map[string]cacheEntry[contract.SkillResource]
}

// NewSkillCache constructs a TTL cache around source. A non-positive ttl disables caching.
func NewSkillCache(source contract.SkillSource, ttl time.Duration) *SkillCache {
	return &SkillCache{
		source:    source,
		ttl:       ttl,
		now:       time.Now,
		pages:     make(map[string]cacheEntry[contract.SkillPage]),
		docs:      make(map[string]cacheEntry[contract.SkillDocument]),
		resources: make(map[string]cacheEntry[contract.SkillResource]),
	}
}

// ListSkills returns a cached skill page when fresh or fetches from the backing source.
func (c *SkillCache) ListSkills(ctx context.Context, query, cursor string, limit int) (contract.SkillPage, error) {
	if c == nil || c.source == nil {
		return contract.SkillPage{}, errors.New("skill cache source is nil")
	}
	key := fmt.Sprintf("%s\x00%s\x00%d", query, cursor, limit)
	if page, ok := c.getPage(key); ok {
		return page, nil
	}
	page, err := c.source.ListSkills(ctx, query, cursor, limit)
	if err != nil {
		return contract.SkillPage{}, err
	}
	c.setPage(key, page)
	return page, nil
}

// LoadSkill returns a cached skill document when fresh or loads it from the backing source.
func (c *SkillCache) LoadSkill(ctx context.Context, id, version string) (contract.SkillDocument, error) {
	if c == nil || c.source == nil {
		return contract.SkillDocument{}, errors.New("skill cache source is nil")
	}
	key := id + "\x00" + version
	if doc, ok := c.getDoc(key); ok {
		return doc, nil
	}
	doc, err := c.source.LoadSkill(ctx, id, version)
	if err != nil {
		return contract.SkillDocument{}, err
	}
	c.setDoc(key, doc)
	return doc, nil
}

// LoadSkillResource returns a cached skill resource when fresh or loads it from the backing source.
func (c *SkillCache) LoadSkillResource(ctx context.Context, id, path, version string) (contract.SkillResource, error) {
	if c == nil || c.source == nil {
		return contract.SkillResource{}, errors.New("skill cache source is nil")
	}
	key := id + "\x00" + path + "\x00" + version
	if res, ok := c.getResource(key); ok {
		return res, nil
	}
	res, err := c.source.LoadSkillResource(ctx, id, path, version)
	if err != nil {
		return contract.SkillResource{}, err
	}
	c.setResource(key, res)
	return res, nil
}

// Invalidate clears all cached pages, documents, and resources.
func (c *SkillCache) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pages = make(map[string]cacheEntry[contract.SkillPage])
	c.docs = make(map[string]cacheEntry[contract.SkillDocument])
	c.resources = make(map[string]cacheEntry[contract.SkillResource])
}

// InvalidateSkill removes cached entries for a specific skill ID and clears listing pages.
func (c *SkillCache) InvalidateSkill(id string) {
	prefix := id + "\x00"
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pages = make(map[string]cacheEntry[contract.SkillPage])
	for k := range c.docs {
		if strings.HasPrefix(k, prefix) {
			delete(c.docs, k)
		}
	}
	for k := range c.resources {
		if strings.HasPrefix(k, prefix) {
			delete(c.resources, k)
		}
	}
}

// getPage fetches an unexpired page entry.
func (c *SkillCache) getPage(key string) (contract.SkillPage, bool) {
	if c.ttl <= 0 {
		return contract.SkillPage{}, false
	}
	c.mu.RLock()
	entry, ok := c.pages[key]
	c.mu.RUnlock()
	if !ok || !c.now().Before(entry.expiresAt) {
		return contract.SkillPage{}, false
	}
	return entry.value, true
}

// setPage stores a page entry with the configured TTL.
func (c *SkillCache) setPage(key string, val contract.SkillPage) {
	if c.ttl <= 0 {
		return
	}
	c.mu.Lock()
	c.pages[key] = cacheEntry[contract.SkillPage]{value: val, expiresAt: c.now().Add(c.ttl)}
	c.mu.Unlock()
}

// getDoc fetches an unexpired skill document entry.
func (c *SkillCache) getDoc(key string) (contract.SkillDocument, bool) {
	if c.ttl <= 0 {
		return contract.SkillDocument{}, false
	}
	c.mu.RLock()
	entry, ok := c.docs[key]
	c.mu.RUnlock()
	if !ok || !c.now().Before(entry.expiresAt) {
		return contract.SkillDocument{}, false
	}
	return entry.value, true
}

// setDoc stores a skill document entry with the configured TTL.
func (c *SkillCache) setDoc(key string, val contract.SkillDocument) {
	if c.ttl <= 0 {
		return
	}
	c.mu.Lock()
	c.docs[key] = cacheEntry[contract.SkillDocument]{value: val, expiresAt: c.now().Add(c.ttl)}
	c.mu.Unlock()
}

// getResource fetches an unexpired skill resource entry.
func (c *SkillCache) getResource(key string) (contract.SkillResource, bool) {
	if c.ttl <= 0 {
		return contract.SkillResource{}, false
	}
	c.mu.RLock()
	entry, ok := c.resources[key]
	c.mu.RUnlock()
	if !ok || !c.now().Before(entry.expiresAt) {
		return contract.SkillResource{}, false
	}
	return entry.value, true
}

// setResource stores a skill resource entry with the configured TTL.
func (c *SkillCache) setResource(key string, val contract.SkillResource) {
	if c.ttl <= 0 {
		return
	}
	c.mu.Lock()
	c.resources[key] = cacheEntry[contract.SkillResource]{value: val, expiresAt: c.now().Add(c.ttl)}
	c.mu.Unlock()
}

// HTTPSkillSource fetches progressive-disclosure skills from a remote HTTP JSON API.
type HTTPSkillSource struct {
	baseURL    string
	client     *http.Client
	headers    map[string]string
	maxBytes   int64
	urlChecker func(string) error
}

// HTTPSkillSourceOption configures optional settings on HTTPSkillSource.
type HTTPSkillSourceOption func(*HTTPSkillSource)

// WithHTTPClient overrides the default HTTP client used by HTTPSkillSource.
func WithHTTPClient(hc *http.Client) HTTPSkillSourceOption {
	return func(s *HTTPSkillSource) {
		if hc != nil {
			s.client = hc
		}
	}
}

// WithHeaders attaches static request headers (e.g., Authorization) to remote skill requests.
func WithHeaders(headers map[string]string) HTTPSkillSourceOption {
	return func(s *HTTPSkillSource) {
		if len(headers) == 0 {
			return
		}
		cp := make(map[string]string, len(headers))
		for k, v := range headers {
			cp[k] = v
		}
		s.headers = cp
	}
}

// WithURLChecker enforces an outbound URL policy check before every remote request.
func WithURLChecker(check func(string) error) HTTPSkillSourceOption {
	return func(s *HTTPSkillSource) {
		s.urlChecker = check
	}
}

// NewHTTPSkillSource creates a remote HTTP contract.SkillSource rooted at baseURL.
func NewHTTPSkillSource(baseURL string, opts ...HTTPSkillSourceOption) (*HTTPSkillSource, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	// Validate scheme and host upfront so invalid URLs fail at startup.
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("invalid remote skill source URL %q", baseURL)
	}
	src := &HTTPSkillSource{
		baseURL:  trimmed,
		client:   &http.Client{Timeout: 15 * time.Second},
		maxBytes: defaultRemoteMaxBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(src)
		}
	}
	return src, nil
}

// ListSkills queries GET /skills with optional query, cursor, and limit parameters.
func (s *HTTPSkillSource) ListSkills(ctx context.Context, query, cursor string, limit int) (contract.SkillPage, error) {
	q := url.Values{}
	if query != "" {
		q.Set("query", query)
	}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	endpoint := s.baseURL + "/skills"
	if encoded := q.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	var page contract.SkillPage
	if err := s.getJSON(ctx, endpoint, &page); err != nil {
		return contract.SkillPage{}, err
	}
	return page, nil
}

// LoadSkill queries GET /skills/{id} with an optional version parameter.
func (s *HTTPSkillSource) LoadSkill(ctx context.Context, id, version string) (contract.SkillDocument, error) {
	endpoint := s.baseURL + "/skills/" + url.PathEscape(id)
	if version != "" {
		endpoint += "?version=" + url.QueryEscape(version)
	}
	var doc contract.SkillDocument
	if err := s.getJSON(ctx, endpoint, &doc); err != nil {
		return contract.SkillDocument{}, err
	}
	return doc, nil
}

// LoadSkillResource queries GET /skills/{id}/resources/{path} with an optional version parameter.
func (s *HTTPSkillSource) LoadSkillResource(ctx context.Context, id, path, version string) (contract.SkillResource, error) {
	endpoint := s.baseURL + "/skills/" + url.PathEscape(id) + "/resources/" + url.PathEscape(path)
	if version != "" {
		endpoint += "?version=" + url.QueryEscape(version)
	}
	var res contract.SkillResource
	if err := s.getJSON(ctx, endpoint, &res); err != nil {
		return contract.SkillResource{}, err
	}
	return res, nil
}

// getJSON performs a policy-checked bounded HTTP GET and decodes JSON into target.
func (s *HTTPSkillSource) getJSON(ctx context.Context, endpoint string, target any) error {
	if s.urlChecker != nil {
		if err := s.urlChecker(endpoint); err != nil {
			return fmt.Errorf("skill source url denied: %w", err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range s.headers {
		req.Header.Set(k, v)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("remote skill source returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, s.maxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > s.maxBytes {
		return fmt.Errorf("remote skill response exceeds %d bytes", s.maxBytes)
	}
	return json.Unmarshal(raw, target)
}

// FileSkillSource adapts a local Loader into the contract.SkillSource interface.
type FileSkillSource struct {
	loader *Loader
}

// NewFileSkillSource wraps a Loader as a contract.SkillSource for uniform caching and composition.
func NewFileSkillSource(loader *Loader) *FileSkillSource {
	return &FileSkillSource{loader: loader}
}

// ListSkills returns static skill summaries matching query from the backing Loader.
func (f *FileSkillSource) ListSkills(_ context.Context, query, _ string, limit int) (contract.SkillPage, error) {
	if f == nil || f.loader == nil {
		return contract.SkillPage{}, errors.New("file skill source loader is nil")
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var items []contract.SkillDescriptor
	for _, s := range f.loader.Summaries(nil) {
		if q != "" && !strings.Contains(strings.ToLower(s.Name+" "+s.Description), q) {
			continue
		}
		items = append(items, contract.SkillDescriptor{
			ID:          s.Name,
			Name:        s.Name,
			Description: s.Description,
			Resources:   append([]string(nil), s.Resources...),
		})
		if limit > 0 && len(items) >= limit {
			break
		}
	}
	return contract.SkillPage{Items: items}, nil
}

// LoadSkill reads a static SKILL.md document from the backing Loader.
func (f *FileSkillSource) LoadSkill(ctx context.Context, id, version string) (contract.SkillDocument, error) {
	if f == nil || f.loader == nil {
		return contract.SkillDocument{}, errors.New("file skill source loader is nil")
	}
	return f.loader.LoadSkill(ctx, id, version)
}

// LoadSkillResource reads a declared resource file from the backing Loader.
func (f *FileSkillSource) LoadSkillResource(ctx context.Context, id, path, version string) (contract.SkillResource, error) {
	if f == nil || f.loader == nil {
		return contract.SkillResource{}, errors.New("file skill source loader is nil")
	}
	return f.loader.LoadSkillResource(ctx, id, path, version)
}
