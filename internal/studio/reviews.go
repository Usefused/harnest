// Holds prepared changes until the user applies them, so the browser can only apply what the user reviewed.
package studio

import (
	"sync"
	"time"
)

const (
	reviewLifetime = 30 * time.Minute
	maxReviews     = 100
)

type pendingReview[T any] struct {
	value   T
	expires time.Time
}

// reviewStore maps an unguessable token to a prepared change.
type reviewStore[T any] struct {
	mu      sync.Mutex
	pending map[string]pendingReview[T]
}

// remember keeps a change and returns its token.
func (r *reviewStore[T]) remember(value T) (string, error) {
	token, err := randomHex(16)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending == nil {
		r.pending = map[string]pendingReview[T]{}
	}
	for key, review := range r.pending {
		if time.Now().After(review.expires) {
			delete(r.pending, key)
		}
	}
	if len(r.pending) >= maxReviews {
		return "", conflict("Too many reviews are open. Apply or close some and try again later.")
	}
	r.pending[token] = pendingReview[T]{value: value, expires: time.Now().Add(reviewLifetime)}
	return token, nil
}

// find returns a change that was not applied yet.
func (r *reviewStore[T]) find(token string) (T, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	review, ok := r.pending[token]
	if !ok || time.Now().After(review.expires) {
		var none T
		return none, conflict("This review expired. Prepare it again.")
	}
	return review.value, nil
}

// forget ends a review, usually because its change was applied.
func (r *reviewStore[T]) forget(token string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.pending, token)
}
