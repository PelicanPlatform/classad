package dbrpc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/db"
)

// overlapConn is a MsgConn that detects concurrent WriteMsg calls. pipeConn serializes
// its own writers, so over it two unlocked client writes are harmless and invisible; the
// CEDAR transport has no such lock, and there they corrupt the stream. This wrapper makes
// the overlap itself the failure: each write counts itself in flight for the whole call,
// including a short sleep that widens the window, and any write that finds another
// already in flight is recorded.
type overlapConn struct {
	MsgConn
	inflight atomic.Int32
	overlaps atomic.Int64
	writes   atomic.Int64
}

func (o *overlapConn) WriteMsg(b []byte) error {
	if o.inflight.Add(1) != 1 {
		o.overlaps.Add(1)
	}
	defer o.inflight.Add(-1)
	o.writes.Add(1)
	time.Sleep(100 * time.Microsecond)
	return o.MsgConn.WriteMsg(b)
}

// smallReader caps every Read at n bytes, so RestoreTable sends one small chunk frame
// per read rather than one per 64 KiB.
type smallReader struct {
	r io.Reader
	n int
}

func (s *smallReader) Read(p []byte) (int, error) {
	if len(p) > s.n {
		p = p[:s.n]
	}
	return s.r.Read(p)
}

// TestRestoreTableWritesHoldWriteMu runs a many-chunk restore upload while other
// goroutines issue calls on the same Client, and fails if any two WriteMsg calls were
// ever in flight at once. The restore's chunk and end frames used to be written without
// writeMu, so they could interleave with any other call's request.
func TestRestoreTableWritesHoldWriteMu(t *testing.T) {
	const (
		nAds     = 100
		readSize = 32
		workers  = 4
	)
	d, err := db.Open("")
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(d)
	cconn, sconn := netPipe()
	oc := &overlapConn{MsgConn: cconn}
	go func() { _ = s.ServeConnOpts(sconn, ServeOptions{Privileged: true}) }()
	c := NewClient(oc)
	defer func() { c.Close(); s.Close(); d.Close() }()
	ctx := context.Background()

	// Token is incompressible, so the snapshot stays large enough for many chunks.
	tx := d.Begin()
	for i := 0; i < nAds; i++ {
		tok := sha256.Sum256([]byte(fmt.Sprint(i)))
		tx.NewClassAd(fmt.Sprintf("job%d", i), mustAd(t, fmt.Sprintf("Owner = \"user%d\"\nToken = \"%x\"", i, tok)))
	}
	tx.Commit()

	var snap bytes.Buffer
	if err := c.Snapshot(ctx, &snap); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if chunks := (snap.Len() + readSize - 1) / readSize; chunks < 50 {
		t.Fatalf("snapshot is %d bytes, only %d chunks; too few to exercise interleaving", snap.Len(), chunks)
	}
	if _, err := c.TruncateTable(ctx, DefaultTable); err != nil {
		t.Fatal(err)
	}

	var (
		stop      = make(chan struct{})
		restoring atomic.Bool
		during    atomic.Int64 // other calls completed while the restore was running
		wg        sync.WaitGroup
		errs      = make(chan error, workers)
	)
	restoring.Store(true)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := c.Tables(ctx); err != nil {
					errs <- err
					return
				}
				if restoring.Load() {
					during.Add(1)
				}
			}
		}()
	}
	rerr := c.RestoreTable(ctx, DefaultTable, &smallReader{r: bytes.NewReader(snap.Bytes()), n: readSize})
	restoring.Store(false)
	close(stop)
	wg.Wait()
	close(errs)

	t.Logf("snapshot %d bytes in %d-byte chunks; %d writes, %d calls completed during the restore", snap.Len(), readSize, oc.writes.Load(), during.Load())
	if n := oc.overlaps.Load(); n != 0 {
		t.Fatalf("%d of %d WriteMsg calls started while another was in flight", n, oc.writes.Load())
	}
	if rerr != nil {
		t.Fatalf("RestoreTable: %v", rerr)
	}
	for err := range errs {
		t.Errorf("concurrent Tables: %v", err)
	}
	if during.Load() == 0 {
		t.Fatal("no other call completed during the restore upload; nothing ran concurrently with it")
	}
	if d.Len() != nAds {
		t.Fatalf("after restore Len = %d, want %d", d.Len(), nAds)
	}
}
