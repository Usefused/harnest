// Package feedback tests build-tag-independent feedback form privacy defaults and reason clearing behavior.
package feedback

import "testing"

// TestDefaultFeedbackFormRulesPrivacyDefaults verifies comments/corrections default off and explicit empty reasons reject all.
func TestDefaultFeedbackFormRulesPrivacyDefaults(t *testing.T) {
	rules := DefaultFeedbackFormRules()
	if rules.AllowComments || rules.AllowCorrections || rules.MaxCommentLen != 0 || rules.MaxCorrectionLen != 0 {
		t.Fatalf("expected privacy-safe defaults off/0, got %+v", rules)
	}
	if err := rules.ValidateVote(&FeedbackVote{Rating: "positive", Comment: "secret"}); err == nil {
		t.Fatalf("expected comment rejected by default rules")
	}
	emptyReasons := FeedbackFormRules{PositiveReasons: []string{}}
	if err := emptyReasons.ValidateVote(&FeedbackVote{Rating: "positive", Reason: "helpful"}); err == nil {
		t.Fatalf("expected explicit empty PositiveReasons to reject 'helpful'")
	}
}
