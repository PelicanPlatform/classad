package dbrpc

import (
	"context"
	"errors"
	"testing"

	"github.com/PelicanPlatform/classad/db"
)

// TestClientMayNotWriteSystemKeys: a client session, at any authorization level, is refused
// every write that names a system key -- NewClassAd, a batch, DestroyClassAd, SetAttribute and
// DeleteAttribute -- with an error matching ErrSystemKey, and the store is left unchanged. The
// server's own writer (the in-process db, and CommitIdempotent's marker) still writes them.
func TestClientMayNotWriteSystemKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts ServeOptions
	}{
		{"write", ServeOptions{}},
		{"daemon", ServeOptions{Privileged: true, Administrator: true, IncludePrivate: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := db.Open("")
			if err != nil {
				t.Fatal(err)
			}
			s := NewServer(d)
			cconn, sconn := netPipe()
			go func() { _ = s.ServeConnOpts(sconn, tc.opts) }()
			c := NewClient(cconn)
			defer func() { c.Close(); s.Close(); d.Close() }()
			ctx := context.Background()

			// An existing system-keyed record, written in-process: the server's own writer.
			sys := idemMarkerKey("k1")
			tx := d.Begin()
			if err = tx.SetAttribute(sys, idemMarkerAttr, "1"); err != nil {
				t.Fatal(err)
			}
			if err = tx.Commit(); err != nil {
				t.Fatalf("in-process write of a system key: %v", err)
			}

			rtx, err := c.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			refused := func(what string, err error) {
				t.Helper()
				if !errors.Is(err, ErrSystemKey) {
					t.Errorf("%s of a system key: err = %v, want ErrSystemKey", what, err)
				}
			}
			forged := idemMarkerKey("k2")
			refused("NewClassAd", rtx.NewClassAd(ctx, forged, idemMarkerAttr+" = 1"))
			refused("DestroyClassAd", rtx.DestroyClassAd(ctx, sys))
			refused("SetAttribute", rtx.SetAttribute(ctx, sys, idemMarkerAttr, "2"))
			refused("DeleteAttribute", rtx.DeleteAttribute(ctx, sys, idemMarkerAttr))
			rej, err := rtx.NewClassAdBatch(ctx, []AdKV{
				{Key: "1.0", Ad: "ClusterId = 1"},
				{Key: forged, Ad: idemMarkerAttr + " = 1"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(rej) != 1 || rej[0].Index != 1 || !errors.Is(rej[0].Cause(), ErrSystemKey) {
				t.Errorf("batch rejects = %+v, want index 1 refused as ErrSystemKey", rej)
			}
			if err = rtx.Commit(ctx); err != nil {
				t.Fatal(err)
			}

			if _, ok := d.LookupClassAd(forged); ok {
				t.Errorf("a client created system key %q", forged)
			}
			ad, ok := d.LookupClassAd(sys)
			if !ok {
				t.Fatalf("system key %q was deleted by a client", sys)
			}
			if v, _ := ad.EvaluateAttrInt(idemMarkerAttr); v != 1 {
				t.Errorf("system key %q changed by a client: %s = %d, want 1", sys, idemMarkerAttr, v)
			}
			if _, ok := d.LookupClassAd("1.0"); !ok {
				t.Error("the batch's ordinary ad was not written")
			}

			// The server's own marker write is unaffected.
			itx, err := c.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err = itx.NewClassAd(ctx, "2.0", "ClusterId = 2"); err != nil {
				t.Fatal(err)
			}
			if err = itx.CommitIdempotent(ctx, "k3"); err != nil {
				t.Fatal(err)
			}
			if _, ok := d.LookupClassAd(idemMarkerKey("k3")); !ok {
				t.Error("CommitIdempotent wrote no marker")
			}
		})
	}
}
