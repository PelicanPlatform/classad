package dbrpc

import (
	"context"
	"testing"
)

// What tracing costs one top-K and one projected query, end to end over a connection: untraced
// (no trace context, the path every unsampled request takes), and traced with a hook that keeps
// nothing. Compare untraced against the same benchmark on a build without the instrumentation.
func BenchmarkTopKTracing(b *testing.B) {
	c, next := phaseCorpus(b, 20000, 100)
	proj := []string{"ClusterId", "Owner", "CompletionDate"}
	discard := func(string) bool { return true }
	run := func(b *testing.B, ctx context.Context, traced bool, call func(context.Context) error) {
		b.ReportAllocs()
		for b.Loop() {
			if err := call(ctx); err != nil {
				b.Fatal(err)
			}
			if traced {
				next()
			}
		}
	}
	topK := func(ctx context.Context) error {
		_, err := c.TopK(ctx, "history", `Owner == "user3"`, proj, "CompletionDate", true, 50)
		return err
	}
	query := func(ctx context.Context) error {
		return c.QueryRawProjectStream(ctx, "history", "ClusterId >= 1000 && ClusterId < 1500", proj, 0, discard)
	}
	b.Run("topk/untraced", func(b *testing.B) { run(b, context.Background(), false, topK) })
	b.Run("topk/traced", func(b *testing.B) { run(b, tracedCtx(), true, topK) })
	b.Run("query/untraced", func(b *testing.B) { run(b, context.Background(), false, query) })
	b.Run("query/traced", func(b *testing.B) { run(b, tracedCtx(), true, query) })
}
