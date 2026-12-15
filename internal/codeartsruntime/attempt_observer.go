package codeartsruntime

import "context"

type chatAttemptObserverKey struct{}

// WithChatAttemptObserver observes actual protocol sends, after credential and
// admission checks. The returned callback receives the initial protocol result;
// a nil result leaves stream lifetime accounting to the caller consuming it.
// Credential maintenance and protocol factory setup are not model attempts.
func WithChatAttemptObserver(ctx context.Context, begin func() func(error)) context.Context {
	return context.WithValue(ctx, chatAttemptObserverKey{}, begin)
}

func observeChatAttempt(ctx context.Context) func(error) {
	if begin, ok := ctx.Value(chatAttemptObserverKey{}).(func() func(error)); ok && begin != nil {
		if finish := begin(); finish != nil {
			return finish
		}
	}
	return func(error) {}
}
