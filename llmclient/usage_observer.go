package llmclient

import "context"

// CallUsage is what a provider reported for one Complete call.
type CallUsage struct {
	// Model is the model the provider says answered, which can differ from
	// the one asked for; empty when it doesn't say.
	Model string
	Usage Usage
}

type usageObserverKey struct{}

// WithUsageObserver returns a context whose Complete calls report their
// usage to fn once the provider has answered. Complete's result is only the
// model's JSON, so this is how a caller that accounts for cost reaches the
// token counts without the Completer interface changing. fn runs on the
// calling goroutine and must not block; a call that fails before an answer
// reports nothing.
func WithUsageObserver(ctx context.Context, fn func(*CallUsage)) context.Context {
	return context.WithValue(ctx, usageObserverKey{}, fn)
}

// ReportUsage tells ctx's observer, if it has one, what a call used. A
// Completer calls it once the provider has answered.
func ReportUsage(ctx context.Context, u *CallUsage) {
	if fn, ok := ctx.Value(usageObserverKey{}).(func(*CallUsage)); ok && fn != nil {
		fn(u)
	}
}
