package dbrpc

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/cedar/stream"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/db"
)

// The size of the epoch ad that wedged a federation hub's mirror of one access point: one record,
// one watch event, too large for one CEDAR frame. Every session ended at it and resumed before it.
const wedgedEventBytes = 2767269

// cedarPipeEncrypted is cedarPipe with AES-GCM on both streams, so frames carry the encryption
// overhead the per-frame bound leaves room for.
func cedarPipeEncrypted(t *testing.T) (client, server MsgConn) {
	t.Helper()
	a, b := net.Pipe()
	sa, sb := stream.NewStream(a), stream.NewStream(b)
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*stream.Stream{sa, sb} {
		if err := s.SetSymmetricKey(key); err != nil {
			t.Fatal(err)
		}
		s.SetEncrypted(true)
	}
	ctx := context.Background()
	return NewCedarConn(ctx, sa), NewCedarConn(ctx, sb)
}

// TestCedarConnCarriesAMessageAcrossFrames: a message larger than one CEDAR frame goes out as
// several and arrives whole, byte for byte, with the messages either side of it intact -- at every
// size where the frame count changes, and up to maxCedarMessage, plain and encrypted.
func TestCedarConnCarriesAMessageAcrossFrames(t *testing.T) {
	sizes := []int{maxCedarFrame, maxCedarFrame + 1, 2*maxCedarFrame - 1, 2 * maxCedarFrame, 2*maxCedarFrame + 1,
		wedgedEventBytes, maxCedarMessage}
	for _, enc := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%v", enc), func(t *testing.T) {
			var a, b MsgConn
			if enc {
				a, b = cedarPipeEncrypted(t)
			} else {
				a, b = cedarPipe()
			}
			defer a.Close()
			defer b.Close()

			var want [][]byte
			for i, n := range sizes {
				m := make([]byte, n)
				if _, err := rand.Read(m); err != nil {
					t.Fatal(err)
				}
				want = append(want, []byte(fmt.Sprintf("before %d", i)), m)
			}
			want = append(want, []byte("last"))

			errc := make(chan error, 1)
			go func() {
				for _, m := range want {
					if err := a.WriteMsg(m); err != nil {
						_ = a.Close() // so the reader fails rather than waits
						errc <- fmt.Errorf("writing %d bytes: %w", len(m), err)
						return
					}
				}
				errc <- nil
			}()
			for i, w := range want {
				got, err := b.ReadMsg()
				if err != nil {
					t.Fatalf("message %d (%d bytes): %v (writer: %v)", i, len(w), err, <-errc)
				}
				if !bytes.Equal(got, w) {
					t.Fatalf("message %d: read %d bytes, want the %d written", i, len(got), len(w))
				}
			}
			if err := <-errc; err != nil {
				t.Fatalf("write: %v", err)
			}
		})
	}
}

// TestCedarConnReadRefusesARunawayMessage: a peer that keeps sending frames past maxCedarMessage
// without ending the message gets an error, not an ever-growing buffer.
func TestCedarConnReadRefusesARunawayMessage(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	w := stream.NewStream(a)
	r := NewCedarConn(context.Background(), stream.NewStream(b))
	go func() {
		frame := make([]byte, maxCedarFrame)
		for range maxCedarMessage/maxCedarFrame + 2 {
			if w.SendPartialMessage(context.Background(), frame) != nil {
				return // the reader gave up and the pipe closed
			}
		}
	}()
	done := make(chan error, 1)
	go func() {
		_, err := r.ReadMsg()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "without ending") {
			t.Fatalf("ReadMsg over a runaway message: %v, want the bound's error", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("ReadMsg neither returned nor refused a message past the bound")
	}
}

// TestWatchEventAcrossFramesArrives: a watch event larger than one CEDAR frame is delivered, in
// order, with the events either side of it -- where it used to end every watch at that event, so a
// mirror resumed before it, met it again, and never got past it.
func TestWatchEventAcrossFramesArrives(t *testing.T) {
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := cat.CreateTable("jobs")
	if err != nil {
		t.Fatal(err)
	}
	f := serveBound(t, cat, true, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, stop, err := f.c.WatchTable(ctx, "jobs", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	put := func(key string, blob int) {
		ad := classad.New()
		ad.InsertAttrString("Blob", strings.Repeat("w", blob))
		if err := tbl.Put(key, ad); err != nil {
			t.Fatal(err)
		}
	}
	put("before", 10)
	put("big", wedgedEventBytes)
	put("after", 10)

	var got []string
	timeout := time.After(20 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("the watch ended after %v", got)
			}
			if ev.Key == "" {
				continue // not an upsert (the catch-up's Synced marker)
			}
			got = append(got, ev.Key)
			if ev.Key == "big" {
				if n := strings.Count(ev.AdText, "w"); n != wedgedEventBytes {
					t.Fatalf("the big event's Blob arrived with %d of its %d bytes", n, wedgedEventBytes)
				}
			}
			if ev.Key == "after" {
				if strings.Join(got, ",") != "before,big,after" {
					t.Fatalf("delivered %v, want [before big after]", got)
				}
				if n := f.meter.refused.Load(); n != 0 {
					t.Fatalf("the transport refused %d frames", n)
				}
				return
			}
		case <-timeout:
			t.Fatalf("the watch did not deliver past the big event; got %v", got)
		}
	}
}

// TestValueRowAcrossFramesArrives: a row larger than one CEDAR frame comes back in a clean read
// with every other row, where it used to fail the read.
func TestValueRowAcrossFramesArrives(t *testing.T) {
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := cat.CreateTable("jobs")
	if err != nil {
		t.Fatal(err)
	}
	const small = 20
	for i := range small {
		ad := classad.New()
		ad.InsertAttr("ClusterId", int64(i))
		ad.InsertAttrString("Blob", "small")
		if perr := tbl.Put(fmt.Sprintf("%d.0", i), ad); perr != nil {
			t.Fatal(perr)
		}
	}
	big := classad.New()
	big.InsertAttr("ClusterId", int64(small))
	big.InsertAttrString("Blob", strings.Repeat("b", wedgedEventBytes))
	if perr := tbl.Put("big.0", big); perr != nil {
		t.Fatal(perr)
	}
	f := serveBound(t, cat, true, 0)
	rows, _, _, err := readValues(f.c, "jobs", []string{"ClusterId", "Blob"}, 0, false)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if rows != small+1 {
		t.Fatalf("read %d rows, want %d", rows, small+1)
	}
	if n := f.meter.refused.Load(); n != 0 {
		t.Fatalf("the transport refused %d frames", n)
	}
}
