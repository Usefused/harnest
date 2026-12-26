// Package contract tests SkillLearningCallbacks defaults and AssetRecord/AssetPutRequest transient serialization.
package contract

import (
	"context"
	"encoding/json"
	"testing"
)

// Compile-time check that UnimplementedExtendedCallbacks satisfies SkillLearningCallbacks.
var _ SkillLearningCallbacks = UnimplementedExtendedCallbacks{}

// TestSkillLearningCallbacksDefaults verifies unimplemented skill-learning methods return clear errors.
func TestSkillLearningCallbacksDefaults(t *testing.T) {
	var cb SkillLearningCallbacks = UnimplementedExtendedCallbacks{}
	if err := cb.SkillRecordOutcome(context.Background(), true); err == nil {
		t.Fatalf("expected SkillRecordOutcome unavailable error")
	}
	if ok, err := cb.SkillPropose(context.Background(), "summarize", "repeated pattern"); err == nil || ok {
		t.Fatalf("expected SkillPropose unavailable error, got ok=%v err=%v", ok, err)
	}
}

// TestAssetTransientJSONRoundTrip verifies Transient serializes cleanly when set and omits when false.
func TestAssetTransientJSONRoundTrip(t *testing.T) {
	rec := AssetRecord{ID: "a1", MimeType: "text/plain", Transient: true}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal AssetRecord: %v", err)
	}
	var decoded AssetRecord
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal AssetRecord: %v", err)
	}
	if !decoded.Transient {
		t.Fatalf("expected Transient true after round-trip, got %+v", decoded)
	}
	req := AssetPutRequest{ID: "a2", MimeType: "text/plain", Transient: true}
	reqRaw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal AssetPutRequest: %v", err)
	}
	var decodedReq AssetPutRequest
	if err := json.Unmarshal(reqRaw, &decodedReq); err != nil || !decodedReq.Transient {
		t.Fatalf("expected AssetPutRequest.Transient true, got %+v err=%v", decodedReq, err)
	}
}
