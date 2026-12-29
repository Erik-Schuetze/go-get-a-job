package notify

import "context"

// Discard accepts notifications without delivering them. It backs profiles
// whose results are read from the store, such as a scoring comparison that
// must not page the operator.
type Discard struct{}

func (Discard) Notify(context.Context, Match) error        { return nil }
func (Discard) NotifyFailure(context.Context, error) error { return nil }
func (Discard) NotifyWarning(context.Context, string, string) error {
	return nil
}
