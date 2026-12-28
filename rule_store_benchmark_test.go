package zenmanage

import (
	"context"
	"testing"
)

// These read flags from loaded rules, from many goroutines at once, as a busy
// server does: on one manager, on a copy that each goroutine keeps, and on a new
// copy for each request, which is what the middleware and IsEnabled make.
func BenchmarkSingle(b *testing.B) {
	ctx := context.Background()
	read := func(b *testing.B, manager *FlagManager) {
		if flag, err := manager.Single(ctx, "color", "default"); err != nil || flag.AsString() != "live" {
			b.Errorf("expected the loaded rules, got %q (error: %v)", flag.AsString(), err)
		}
	}
	for name, managerFor := range map[string]func(*FlagManager) func() *FlagManager{
		"one manager": func(m *FlagManager) func() *FlagManager { return func() *FlagManager { return m } },
		"a copy per goroutine": func(m *FlagManager) func() *FlagManager {
			c := m.WithContext(bob)
			return func() *FlagManager { return c }
		},
		"a new copy per request": func(m *FlagManager) func() *FlagManager { return func() *FlagManager { return m.WithContext(bob) } },
	} {
		b.Run(name, func(b *testing.B) {
			manager := newColorAPI(b, "live").manager(b, NewInMemoryCache())
			read(b, manager)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				next := managerFor(manager)
				for pb.Next() {
					read(b, next())
				}
			})
		})
	}
}
