// File learning_test.go tests decision-based skill selection, caching, and remote sources.
package skills

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// stubDecisionProvider implements contract.DecisionProvider for DecisionSkillSelector tests.
type stubDecisionProvider struct {
	caps   contract.DecisionCapabilities
	scores map[string]float64
	err    error
}

// Capabilities reports stub capabilities.
func (s stubDecisionProvider) Capabilities() contract.DecisionCapabilities { return s.caps }

// Decide returns a scripted score for the candidate skill.
func (s stubDecisionProvider) Decide(_ context.Context, req contract.DecisionRequest) (contract.DecisionResult, error) {
	if s.err != nil {
		return contract.DecisionResult{}, s.err
	}
	var name string
	if m, ok := req.Input.(map[string]any); ok {
		name, _ = m["skill"].(string)
	}
	val := s.scores[name]
	return contract.DecisionResult{Kind: contract.DecisionKindScore, Score: &val}, nil
}

// TestDecisionSkillSelectorExplicitErrorAndProvider verifies unconfigured errors, opt-in fallback, provider scoring, and $mentions.
func TestDecisionSkillSelectorExplicitErrorAndProvider(t *testing.T) {
	cands := []Summary{
		{Name: "sql", Description: "SQL tuning"},
		{Name: "k8s", Description: "Kubernetes ops"},
	}
	thresh := 0.5
	spec := &agentir.SkillSelectionSpec{Mode: "decision", Threshold: &thresh}

	// Unconfigured selector must return an explicit error by default.
	if _, err := (DecisionSkillSelector{}).Select(context.Background(), "sql query", cands, spec); !errors.Is(err, ErrDecisionProviderUnconfigured) {
		t.Fatalf("expected ErrDecisionProviderUnconfigured, got %v", err)
	}
	// Opt-in fallback returns explicit UsedFallback=true metadata.
	fbRes, err := (DecisionSkillSelector{FallbackToKeyword: true}).SelectWithMeta(context.Background(), "sql query", cands, spec)
	if err != nil || !fbRes.UsedFallback || len(fbRes.Skills) != 1 || fbRes.Skills[0].Name != "sql" {
		t.Fatalf("unexpected fallback result: %+v err=%v", fbRes, err)
	}
	// Injected DecisionProvider ranks skills and $mention forces inclusion.
	sel := DecisionSkillSelector{
		Provider: stubDecisionProvider{
			caps:   contract.DecisionCapabilities{Kinds: []contract.DecisionKind{contract.DecisionKindScore}, SupportsScores: true},
			scores: map[string]float64{"sql": 0.9, "k8s": 0.1},
		},
	}
	res, err := sel.SelectWithMeta(context.Background(), "slow join please use $k8s", cands, spec)
	if err != nil || res.UsedFallback || len(res.Skills) != 2 || res.Skills[0].Name != "k8s" {
		t.Fatalf("expected $k8s + sql from provider selection, got %+v err=%v", res, err)
	}
}

// TestSkillCacheAndHTTPSource verifies TTL caching, expiry invalidation, and remote HTTP SkillSource loading.
func TestSkillCacheAndHTTPSource(t *testing.T) {
	hits := 0
	srv := newMockSkillHTTPServer(t, &hits)
	defer srv.Close()
	httpSrc, err := NewHTTPSkillSource(srv.URL, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewHTTPSkillSource: %v", err)
	}
	assertSkillCacheHits(t, httpSrc, &hits)
	blocked, _ := NewHTTPSkillSource(srv.URL, WithURLChecker(func(string) error { return errors.New("denied") }))
	if _, err := blocked.ListSkills(context.Background(), "", "", 10); err == nil {
		t.Fatalf("expected URLChecker denial")
	}
}

// newMockSkillHTTPServer serves remote /skills endpoints while counting requests.
func newMockSkillHTTPServer(t *testing.T, hits *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		switch r.URL.Path {
		case "/skills":
			_ = json.NewEncoder(w).Encode(contract.SkillPage{Items: []contract.SkillDescriptor{{ID: "s1", Name: "s1", Description: "d"}}})
		case "/skills/s1":
			_ = json.NewEncoder(w).Encode(contract.SkillDocument{Descriptor: contract.SkillDescriptor{ID: "s1", Name: "s1"}, Content: "body"})
		case "/skills/s1/resources/ref.md":
			_ = json.NewEncoder(w).Encode(contract.SkillResource{SkillID: "s1", Path: "ref.md", Content: "res"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// assertSkillCacheHits verifies caching within TTL, refresh after expiry, and document/resource loads.
func assertSkillCacheHits(t *testing.T, httpSrc *HTTPSkillSource, hits *int) {
	t.Helper()
	now := time.Now()
	cache := NewSkillCache(httpSrc, 30*time.Second)
	cache.now = func() time.Time { return now }
	_, _ = cache.ListSkills(context.Background(), "", "", 10)
	_, _ = cache.ListSkills(context.Background(), "", "", 10)
	if *hits != 1 {
		t.Fatalf("expected 1 remote hit due to cache, got %d", *hits)
	}
	now = now.Add(31 * time.Second)
	_, _ = cache.ListSkills(context.Background(), "", "", 10)
	if *hits != 2 {
		t.Fatalf("expected cache miss after TTL expiry, got %d", *hits)
	}
	if doc, err := cache.LoadSkill(context.Background(), "s1", ""); err != nil || doc.Content != "body" {
		t.Fatalf("LoadSkill failed: %+v err=%v", doc, err)
	}
	if res, err := cache.LoadSkillResource(context.Background(), "s1", "ref.md", ""); err != nil || res.Content != "res" {
		t.Fatalf("LoadSkillResource failed: %+v err=%v", res, err)
	}
}
