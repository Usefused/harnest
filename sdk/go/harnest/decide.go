// Asks the project's decision model from any hook or tool.
package harnest

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/usefused/harnest/sdk/go/internal/unit"
)

// Decide asks the decision model questions about input, all in one call. Build them with Predicate, Choice and Score.
// Each answer has the name of its question. Your code decides what to do with it.
//
// It works with the context of every hook and tool, and needs only the model that Lifecycle.DecisionModel connects. The
// model treats input as data, so put text from users there and not into a question.
func Decide(ctx context.Context, input any, questions ...DecisionRequest) (map[string]DecisionResult, error) {
	// No questions still send a list.
	if questions == nil {
		questions = []DecisionRequest{}
	}
	answers := map[string]DecisionResult{}
	if c, ok := unit.FromContext(ctx); ok {
		err := c.EvaluateDecisions(ctx, input, questions, &answers)
		return answers, err
	}
	// Hooks such as BeforeModel have a plain context, which carries the way back to the runtime.
	if ctx != nil {
		if host, ok := ctx.Value(hookHostKey{}).(hookHost); ok {
			err := host(ctx, "decision.evaluate", map[string]any{"input": input, "questions": questions}, &struct {
				Answers *map[string]DecisionResult `json:"answers"`
			}{&answers})
			return answers, err
		}
	}
	return nil, errors.New("harnest: Decide can only run inside a hook or tool; pass on the context that it received")
}

// hookHostKey finds the way back to the runtime in the context of a hook.
type hookHostKey struct{}

// hookHost sends one operation to the runtime and decodes its result into out.
type hookHost func(ctx context.Context, op string, args map[string]any, out any) error

// withHookHost lets the listeners of one hook call reach the runtime, as tools do.
func (u *unitRunner) withHookHost(ctx context.Context, req HookRequest, callbackURL, token string) context.Context {
	// Tests and older hosts send no address.
	if callbackURL == "" {
		return ctx
	}
	return context.WithValue(ctx, hookHostKey{}, hookHost(func(ctx context.Context, op string, args map[string]any, out any) error {
		result, kind, err := u.forwardHostCallback(&pendingUnitCall{
			ctx: ctx, invocationID: req.InvocationID, sessionID: req.SessionID, callID: req.CallID, principal: req.Principal,
			callbackURL: callbackURL, callbackToken: token,
		}, op, args)
		if err != nil {
			return &unit.HostError{Op: op, Kind: kind, Message: err.Error()}
		}
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, out)
	}))
}

// Yes reports whether the answer to a Predicate is yes. A missing answer is a no.
func (r DecisionResult) Yes() bool {
	return r.Predicate != nil && *r.Predicate
}
