package navigo

import (
	"context"
	"errors"
	"runtime"
	"testing"
)

func TestGuardRuleMustAnswer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		rule  GuardRule
		allow bool
		fails bool
	}{
		{"allows", func(context.Context, GuardedRequest) bool { return true }, true, false},
		{"stops", func(context.Context, GuardedRequest) bool { return false }, false, false},
		{"panics", func(context.Context, GuardedRequest) bool { panic("bug") }, false, true},
		{"exits", func(context.Context, GuardedRequest) bool { runtime.Goexit(); return true }, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			allow, reason := (&guard{rule: tt.rule}).ask(t.Context(), GuardedRequest{})
			if allow != tt.allow || (reason != nil) != tt.fails {
				t.Errorf("ask() = %t, %v, want %t and an error: %t", allow, reason, tt.allow, tt.fails)
			}
		})
	}
}

func TestGuardStopsWhenRuleIsLate(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	release := make(chan struct{})
	defer close(release)
	g := &guard{rule: func(context.Context, GuardedRequest) bool {
		cancel()
		<-release
		return true
	}}
	if allow, reason := g.ask(ctx, GuardedRequest{}); allow || !errors.Is(reason, errGuardRuleTimeout) {
		t.Errorf("ask() = %t, %v, want a stop for taking too long", allow, reason)
	}
}

func TestGuardNeedsRule(t *testing.T) {
	t.Parallel()

	if err := (&Browser{}).Guard(t.Context(), nil, nil); err == nil {
		t.Error("Guard() with a nil rule worked")
	}
}
