package openai

import (
	"sync"
	"testing"
	"time"
)

// TestTimingMarksAreConcurrencySafe drives the marks from several goroutines at
// once, the way the stream keepalive and the handler do in production. The purpose
// is twofold: it documents that these fields are shared, and under `go test -race`
// it fails if the guards are ever removed. The assertion itself only checks that
// one sentinel survives, since scheduling decides which goroutine wins.
func TestTimingMarksAreConcurrencySafe(t *testing.T) {
	sc := &requestScope{start: time.Now()}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				sc.markFirstByte()
				sc.markPayload()
				sc.markUpstreamHeader()
				_, _, _ = sc.timingSplit()
				_ = delayCause(sc, statusClientClosedRequest, 20000)
			}
		}()
	}
	wg.Wait()

	if sc.snapshot().firstByte.IsZero() {
		t.Fatal("first byte was never recorded")
	}
}
