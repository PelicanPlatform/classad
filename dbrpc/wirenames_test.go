package dbrpc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/wire"
	"github.com/PelicanPlatform/classad/db"
	"github.com/PelicanPlatform/classad/parser"
)

// THE NAME-TABLE FORM AGAINST THE INLINE FORM.
//
// The name table changes how a row crosses and nothing about which row it is, so every test
// here runs the same request twice against one server -- once from a client that asks for the
// table, once from one that does not -- and compares the decoded ads. The corpus is shaped like
// job history: a few dozen attributes, an expression whose references the closure adds, records
// that lack attributes, a name that first appears near the end of the stream, and a record that
// spells a projected name in another case.

// wnProjection is what a utilization view of history asks for.
var wnProjection = []string{
	"ClusterId", "ProcId", "GlobalJobId", "Owner", "User", "AcctGroup", "JobUniverse",
	"JobStatus", "ExitCode", "QDate", "JobStartDate", "JobCurrentStartDate", "CompletionDate",
	"EnteredCurrentStatus", "RemoteWallClockTime", "CumulativeRemoteUserCpu",
	"CumulativeRemoteSysCpu", "RequestCpus", "RequestMemory", "RequestDisk", "RequestGpus",
	"CpusProvisioned", "MemoryProvisioned", "DiskProvisioned", "MemoryUsage", "CpuEfficiency",
	"GpusUsage", "ImageSize", "DiskUsage", "LastRemoteHost", "MachineAttrGLIDEIN_Site0",
	"NumJobStarts", "ProjectName",
}

// wnHistoryAd is record i of n, in old-ClassAd text.
//
// MemoryUsage and CpuEfficiency are expressions over attributes outside the projection, so a
// closure read carries those too. GpusUsage exists only in the last tenth of the records and
// references an attribute nothing earlier has; the first twentieth reference RemoteUserCpuLegacy
// instead of RemoteUserCpu. So in either stream order one closure name first appears late.
// RequestGpus is in a few records only. Every 997th record spells Owner as OWNER.
func wnHistoryAd(i, n int) string {
	owner := fmt.Sprintf("user%03d", i%137)
	var b strings.Builder
	line := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	line("MyType = \"Job\"")
	line("TargetType = \"Machine\"")
	line("ClusterId = %d", 4000000+i/10)
	line("ProcId = %d", i%10)
	line("GlobalJobId = \"ap40.uw.osg-htc.org#%d.%d#%d\"", 4000000+i/10, i%10, 1730000000+i)
	if i%997 == 0 {
		line("OWNER = \"%s\"", owner)
	} else {
		line("Owner = \"%s\"", owner)
	}
	line("User = \"%s@ap40.uw.osg-htc.org\"", owner)
	line("AcctGroup = \"group_%d\"", i%11)
	line("JobUniverse = 5")
	line("JobStatus = 4")
	line("ExitCode = %d", i%3)
	line("ExitBySignal = false")
	line("QDate = %d", 1730000000+i)
	line("JobStartDate = %d", 1730000100+i)
	line("JobCurrentStartDate = %d", 1730000200+i)
	line("CompletionDate = %d", 1730003800+i)
	line("EnteredCurrentStatus = %d", 1730003800+i)
	line("RemoteWallClockTime = %d.0", 3600+i%500)
	line("CumulativeRemoteUserCpu = %d.0", 3000+i%400)
	line("CumulativeRemoteSysCpu = %d.0", 40+i%30)
	line("RemoteUserCpu = %d.0", 3000+i%400)
	line("RequestCpus = %d", 1+i%4)
	line("RequestMemory = %d", 1024*(1+i%8))
	line("RequestDisk = %d", 1048576*(1+i%5))
	if i%50 == 0 {
		line("RequestGpus = 1")
	}
	line("CpusProvisioned = %d", 1+i%4)
	line("MemoryProvisioned = %d", 1024*(1+i%8))
	line("DiskProvisioned = %d", 1048576*(1+i%5))
	line("ResidentSetSize_RAW = %d", 500000+i*7)
	line("MemoryUsage = ((ResidentSetSize_RAW + 1023) / 1024)")
	if i < n/20 {
		// The oldest records: an archive streams newest first, so this closure name first
		// appears in the stream's last frames.
		line("RemoteUserCpuLegacy = %d.0", 2900+i%400)
		line("CpuEfficiency = RemoteUserCpuLegacy / (RemoteWallClockTime * RequestCpus)")
	} else {
		line("CpuEfficiency = RemoteUserCpu / (RemoteWallClockTime * RequestCpus)")
	}
	if i >= n-n/10 {
		line("GpuUsageSeconds = %d", 100+i)
		line("GpusUsage = GpuUsageSeconds / RemoteWallClockTime")
	}
	line("ImageSize = %d", 600000+i*3)
	line("DiskUsage = %d", 40000+i)
	line("Cmd = \"/home/%s/analysis/run_%d.sh\"", owner, i%13)
	line("Iwd = \"/home/%s/analysis\"", owner)
	line("LastRemoteHost = \"slot1_%d@e%04d.chtc.wisc.edu\"", i%32, i%2000)
	line("MachineAttrGLIDEIN_Site0 = \"%s\"", []string{"UW-Madison", "Nebraska", "Purdue", "SDSC"}[i%4])
	line("NumJobStarts = %d", 1+i%2)
	line("NumShadowStarts = %d", 1+i%2)
	line("BytesSent = %d", 10000+i)
	line("BytesRecvd = %d", 20000+i)
	line("ProjectName = \"Project_%d\"", i%17)
	line("Requirements = (TARGET.Arch == \"X86_64\") && (TARGET.OpSys == \"LINUX\") && (TARGET.Memory >= RequestMemory)")
	return b.String()
}

// recConn records what crosses a client's connection: the frames it reads, and the requests
// it writes.
type recConn struct {
	MsgConn
	mu          sync.Mutex
	keep        bool
	in, out     [][]byte
	inBytes     int
	inFrames    int
	maxInFrame  int
	outRequests int
}

func (c *recConn) ReadMsg() ([]byte, error) {
	b, err := c.MsgConn.ReadMsg()
	if err == nil {
		c.mu.Lock()
		c.inBytes += len(b)
		c.inFrames++
		c.maxInFrame = max(c.maxInFrame, len(b))
		if c.keep {
			c.in = append(c.in, append([]byte(nil), b...))
		}
		c.mu.Unlock()
	}
	return b, err
}

func (c *recConn) WriteMsg(b []byte) error {
	c.mu.Lock()
	c.outRequests++
	if c.keep {
		c.out = append(c.out, append([]byte(nil), b...))
	}
	c.mu.Unlock()
	return c.MsgConn.WriteMsg(b)
}

func (c *recConn) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.in, c.out = nil, nil
	c.inBytes, c.inFrames, c.maxInFrame, c.outRequests = 0, 0, 0, 0
}

// wnFixture is one server over a catalog holding the corpus three ways -- an archive, a table,
// and a second table to join against -- with two clients: names asks for the table, plain does
// not.
type wnFixture struct {
	cat              *db.Catalog
	s                *Server
	names, plain     *Client
	namesRec, plainR *recConn
}

func newWNFixture(tb testing.TB, n int) *wnFixture {
	tb.Helper()
	cat, err := db.OpenCatalog(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	arch, err := cat.CreateArchiveTable("history", db.ArchiveConfig{
		ValueAttrs: []string{"ClusterId"}, ZoneAttrs: []string{"CompletionDate"}, SegmentSize: 1 << 20,
	})
	if err != nil {
		tb.Fatal(err)
	}
	jobs, err := cat.CreateTable("jobs")
	if err != nil {
		tb.Fatal(err)
	}
	starts, err := cat.CreateTable("starts")
	if err != nil {
		tb.Fatal(err)
	}
	tx, stx := jobs.Begin(), starts.Begin()
	for i := 0; i < n; i++ {
		text := wnHistoryAd(i, n)
		if err := arch.AppendOld(text); err != nil {
			tb.Fatal(err)
		}
		if !tx.NewClassAdOld(fmt.Sprint(i), text) {
			tb.Fatalf("record %d did not parse", i)
		}
		if i%3 == 0 {
			stx.NewClassAdOld(fmt.Sprint(i), fmt.Sprintf("ClusterId = %d\nProcId = %d\nStartHost = \"e%04d\"\nStartAttempt%d = true",
				4000000+i/10, i%10, i%2000, i%5))
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	if err := stx.Commit(); err != nil {
		tb.Fatal(err)
	}
	s := NewServerCatalog(cat)
	f := &wnFixture{cat: cat, s: s}
	f.names, f.namesRec = f.client(tb, s.SessionAttrs())
	f.plain, f.plainR = f.client(tb, s.SessionAttrs())
	f.plain.noWireNames = true
	tb.Cleanup(func() { f.names.Close(); f.plain.Close(); s.Close(); cat.Close() })
	return f
}

// client opens another connection to the fixture's server, telling the client attrs.
func (f *wnFixture) client(tb testing.TB, attrs map[string]string) (*Client, *recConn) {
	tb.Helper()
	cconn, sconn := netPipe()
	go func() { _ = f.s.ServeConnOpts(sconn, ServeOptions{IncludePrivate: true, Privileged: true}) }()
	rc := &recConn{MsgConn: cconn}
	c := NewClient(rc, WithPeerSessionAttrs(attrs))
	tb.Cleanup(func() { _ = cconn.Close() })
	return c, rc
}

// attrsWithout is the server's advertisement with one feature removed: a server that predates it.
func attrsWithout(s *Server, drop Feature) map[string]string {
	attrs := s.SessionAttrs()
	var kept []string
	for _, name := range strings.Split(attrs[SessionAttrFeatures], ",") {
		if name != string(drop) {
			kept = append(kept, name)
		}
	}
	attrs[SessionAttrFeatures] = strings.Join(kept, ",")
	return attrs
}

// renderRow decodes a row the way consumers do and renders it.
func renderRow(tb testing.TB, row []byte) string {
	tb.Helper()
	ad, err := wire.DecodeInline(row)
	if err != nil {
		tb.Fatalf("a wire row did not decode: %v", err)
	}
	return classad.FromAST(ad).String()
}

// wnOp is one wire-row stream request, run through a given client.
type wnOp struct {
	name    string
	ordered bool // rows arrive in a deterministic order, so compare in order
	run     func(c *Client, yield func([]byte) bool) error
}

func wnOps() []wnOp {
	ctx := context.Background()
	joinOn := func(proj bool) JoinRequest {
		jr := JoinRequest{Spec: db.JoinSpec{
			Kind:  db.JoinLeft,
			Left:  db.JoinSide{Table: "jobs", Alias: "j"},
			Right: db.JoinSide{Table: "starts", Alias: "s"},
			Cond:  []string{"j.ClusterId == s.ClusterId", "j.ProcId == s.ProcId"},
			Equi:  []db.JoinEqui{{Left: "ClusterId", Right: "ClusterId"}, {Left: "ProcId", Right: "ProcId"}},
		}}
		if proj {
			jr.Spec.Left.Project = []string{"ClusterId", "ProcId", "Owner", "MemoryUsage"}
			jr.Spec.Right.Project = []string{"StartHost", "ProcId"}
		}
		return jr
	}
	chain := JoinRequest{Spec: db.JoinSpec{
		Left: db.JoinSide{Table: "jobs", Alias: "j", Project: []string{"ClusterId", "ProcId", "Owner"}},
		Steps: []db.JoinStep{{
			Kind: db.JoinInner,
			Side: db.JoinSide{Table: "starts", Alias: "s", Project: []string{"StartHost"}},
			Cond: []string{"j.ClusterId == s.ClusterId", "j.ProcId == s.ProcId"},
			Equi: []db.JoinEqui{{Left: "ClusterId", Right: "ClusterId"}, {Left: "ProcId", Right: "ProcId"}},
		}},
	}}
	band := JoinRequest{Spec: db.JoinSpec{
		Kind:  db.JoinInner,
		Left:  db.JoinSide{Table: "starts", Alias: "s", Project: []string{"ClusterId", "StartHost"}},
		Right: db.JoinSide{Table: "jobs", Alias: "j", Project: []string{"ClusterId", "ProcId", "ExitCode"}},
		Cond:  []string{"j.ClusterId == s.ClusterId", "j.ExitCode >= 0", "j.ExitCode <= 1"},
		Equi:  []db.JoinEqui{{Left: "ClusterId", Right: "ClusterId"}},
		Band:  []db.JoinBand{{Attr: "ExitCode", Lo: "0", Hi: "1"}},
	}}
	wireq := func(table string, attrs []string, refs bool) func(c *Client, yield func([]byte) bool) error {
		return func(c *Client, yield func([]byte) bool) error {
			if refs {
				return c.QueryRawWireRefsStream(ctx, table, "true", attrs, 0, false, yield)
			}
			return c.QueryRawWireStream(ctx, table, "true", attrs, 0, false, yield)
		}
	}
	topk := func(c *Client, yield func([]byte) bool) error {
		groups, err := c.TopKRowsPerGroupTable(ctx, "history", "true", TopKRowsSpec{
			GroupCols: []db.GroupCol{{Attr: "Owner"}},
			OrderBy:   []TopKOrderTerm{{Attr: "QDate", Desc: true}, {Attr: "ProcId"}},
			K:         7,
			Attrs:     wnProjection,
		})
		for _, g := range groups {
			for _, r := range g.Rows {
				if !yield(r) {
					return err
				}
			}
		}
		return err
	}
	return []wnOp{
		{"QueryRawWire/archive", true, wireq("history", wnProjection, false)},
		{"QueryRawWire/archive/whole", true, wireq("history", nil, false)},
		{"QueryRawWire/table", false, wireq("jobs", wnProjection, false)},
		{"QueryRawWireRefs/archive", true, wireq("history", wnProjection, true)},
		{"QueryRawWireRefs/table", false, wireq("jobs", wnProjection, true)},
		{"JoinWire/projected", false, func(c *Client, y func([]byte) bool) error { return c.JoinWire(ctx, joinOn(true), false, y) }},
		{"JoinWire/whole", false, func(c *Client, y func([]byte) bool) error { return c.JoinWire(ctx, joinOn(false), false, y) }},
		{"JoinWire/stats", false, func(c *Client, y func([]byte) bool) error {
			return c.JoinWireStats(ctx, joinOn(true), false, y, &JoinStatsReport{})
		}},
		{"JoinChainWire", false, func(c *Client, y func([]byte) bool) error { return c.JoinWire(ctx, chain, false, y) }},
		{"JoinBandWire", false, func(c *Client, y func([]byte) bool) error { return c.JoinWire(ctx, band, false, y) }},
		{"TopKRows", true, topk},
	}
}

// collect runs op through c and renders every row.
func (op wnOp) collect(tb testing.TB, c *Client) []string {
	tb.Helper()
	var out []string
	if err := op.run(c, func(row []byte) bool {
		out = append(out, renderRow(tb, row))
		return true
	}); err != nil {
		tb.Fatalf("%s: %v", op.name, err)
	}
	if !op.ordered {
		sort.Strings(out)
	}
	return out
}

// TestWireNamesAgreesWithInline is the oracle: for every wire-row stream op, the rows a
// name-table stream decodes to are the rows the inline stream decodes to.
func TestWireNamesAgreesWithInline(t *testing.T) {
	const n = 3000
	f := newWNFixture(t, n)
	for _, op := range wnOps() {
		t.Run(op.name, func(t *testing.T) {
			want := op.collect(t, f.plain)
			f.namesRec.reset()
			got := op.collect(t, f.names)
			if len(want) == 0 {
				t.Fatal("the request returned no rows, so it compares nothing")
			}
			if len(got) != len(want) {
				t.Fatalf("names stream gave %d rows, inline stream %d", len(got), len(want))
			}
			// The names form has to have been used, or this compares the inline form to itself.
			namesBytes := f.namesRec.inBytes
			f.plainR.reset()
			op.collect(t, f.plain)
			if namesBytes >= f.plainR.inBytes {
				t.Errorf("names stream %d bytes, inline %d: the table was not used", namesBytes, f.plainR.inBytes)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("row %d differs:\n inline: %s\n names:  %s", i, want[i], got[i])
				}
			}
		})
	}
}

// TestWireNamesCorpusCoversTheHardCases checks the fixture rather than the code: an oracle over
// a corpus without late names, closure names, missing attributes or a respelled name would pass
// whatever the table did with them.
func TestWireNamesCorpusCoversTheHardCases(t *testing.T) {
	const n = 3000
	f := newWNFixture(t, n)
	rows := wnOps()[3].collect(t, f.plain) // QueryRawWireRefs/archive, newest first
	has := func(row, attr string) bool { return strings.Contains(row, attr+" = ") }
	if !has(rows[0], "GpuUsageSeconds") || has(rows[len(rows)-1], "GpuUsageSeconds") {
		t.Error("the closure name GpuUsageSeconds is not confined to the late records")
	}
	if !has(rows[0], "ResidentSetSize_RAW") || !has(rows[0], "RemoteUserCpu") {
		t.Error("the closure did not add the references of MemoryUsage and CpuEfficiency")
	}
	missing, respelled := false, false
	for _, r := range rows {
		missing = missing || !has(r, "RequestGpus")
		respelled = respelled || has(r, "OWNER")
	}
	if !missing || !respelled {
		t.Errorf("corpus lacks a record without RequestGpus (%v) or one spelling OWNER (%v)", !missing, !respelled)
	}
}

// wnStreamFrames is the names stream's batch frames from rec, parsed: per frame, its row count,
// its trailer's names, and its length.
type wnFrame struct {
	rows  int
	names []string
	size  int
}

func wnStreamFrames(tb testing.TB, rec *recConn, trailer bool) []wnFrame {
	tb.Helper()
	var out []wnFrame
	for _, fr := range rec.in {
		_, status, body, ok := respHeader(fr)
		if !ok || status != stStream {
			continue
		}
		n := int(body.i32())
		for i := 0; i < n; i++ {
			body.bytesRef()
		}
		w := wnFrame{rows: n, size: len(fr)}
		if trailer {
			k := int(body.i32())
			for i := 0; i < k; i++ {
				w.names = append(w.names, body.str())
			}
			if body.err != nil || len(body.b) != 0 {
				tb.Fatalf("a batch frame's trailer did not parse to the frame's end (err %v, %d left)", body.err, len(body.b))
			}
		}
		out = append(out, w)
	}
	return out
}

// TestWireNamesSendsEachNameOnce pins the table's two invariants on the wire: a name the client
// sent in its projection is never sent back, and any other name is sent exactly once, before or
// in the frame of the first row that uses it.
func TestWireNamesSendsEachNameOnce(t *testing.T) {
	const n = 3000
	f := newWNFixture(t, n)
	f.namesRec.keep = true
	op := wnOps()[3] // QueryRawWireRefs/archive
	got := op.collect(t, f.names)
	frames := wnStreamFrames(t, f.namesRec, true)
	if len(frames) < 3 {
		t.Fatalf("the stream took %d frames; the test needs several", len(frames))
	}
	seen := map[string]int{}
	for i, fr := range frames {
		for _, name := range fr.names {
			if slices.Contains(wnProjection, name) {
				t.Errorf("frame %d sends the projected name %q", i, name)
			}
			if prev, dup := seen[name]; dup {
				t.Errorf("name %q sent in frame %d and again in frame %d", name, prev, i)
			}
			seen[name] = i
		}
	}
	// Every non-projected name the rows use was sent: the decode above would have failed
	// otherwise. Check the converse -- nothing was sent that no row uses.
	all := strings.Join(got, "\n")
	for name := range seen {
		if !strings.Contains(all, name) {
			t.Errorf("name %q was sent but no row uses it", name)
		}
	}
	// A closure name rides the frame of the first row that uses it. Newest first, the
	// GpuUsageSeconds records lead the stream and the RemoteUserCpuLegacy ones end it.
	frameOf := func(row int) int {
		for i, fr := range frames {
			if row < fr.rows {
				return i
			}
			row -= fr.rows
		}
		return -1
	}
	for _, name := range []string{"GpuUsageSeconds", "RemoteUserCpuLegacy"} {
		first := slices.IndexFunc(got, func(r string) bool { return strings.Contains(r, name+" = ") })
		fi, ok := seen[name]
		switch {
		case first < 0:
			t.Errorf("no row carries %s; the fixture is wrong", name)
		case !ok:
			t.Errorf("%s was never sent", name)
		case fi != frameOf(first):
			t.Errorf("%s sent in frame %d; its first row (%d) is in frame %d", name, fi, first, frameOf(first))
		}
	}
	if fi := seen["RemoteUserCpuLegacy"]; fi < len(frames)-2 {
		t.Errorf("RemoteUserCpuLegacy first sent in frame %d of %d; the fixture should put it last", fi, len(frames))
	}
	if _, ok := seen["OWNER"]; !ok {
		t.Error("the respelled OWNER was not given its own name: the table folded case")
	}
}

// TestWireNamesTableBytesCountAgainstTheBudget: the trailer is inside WireBatchBudget. Rows that
// each introduce several long names make the trailer most of the frame, so a server that left
// it out of the budget would build frames many times the budget.
func TestWireNamesTableBytesCountAgainstTheBudget(t *testing.T) {
	old := WireBatchBudget
	WireBatchBudget = 2048
	defer func() { WireBatchBudget = old }()

	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, err := cat.CreateTable("wide")
	if err != nil {
		t.Fatal(err)
	}
	tx := d.Begin()
	pad := strings.Repeat("x", 60)
	for i := 0; i < 300; i++ {
		tx.NewClassAdOld(fmt.Sprint(i), fmt.Sprintf("A%[1]d_%[2]s_0 = 1\nA%[1]d_%[2]s_1 = 2\nA%[1]d_%[2]s_2 = 3\nA%[1]d_%[2]s_3 = 4", i, pad))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f := &wnFixture{cat: cat, s: NewServerCatalog(cat)}
	f.names, f.namesRec = f.client(t, f.s.SessionAttrs())
	defer func() { f.names.Close(); f.s.Close(); cat.Close() }()
	f.namesRec.keep = true

	rows := 0
	if err := f.names.QueryRawWireStream(context.Background(), "wide", "true", nil, 0, false, func(row []byte) bool {
		rows++
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if rows != 300 {
		t.Fatalf("got %d rows, want 300", rows)
	}
	const head = 12 + 4 // response head, row count
	frames := wnStreamFrames(t, f.namesRec, true)
	multi := 0
	for i, fr := range frames {
		if len(fr.names) == 0 {
			t.Fatalf("frame %d introduced no name; the fixture is not exercising the trailer", i)
		}
		if fr.rows > 1 {
			multi++
			if payload := fr.size - head; payload > WireBatchBudget {
				t.Errorf("frame %d: %d rows and %d names in %d payload bytes, over the %d budget",
					i, fr.rows, len(fr.names), payload, WireBatchBudget)
			}
		}
	}
	if multi == 0 {
		t.Fatal("no frame batched more than one row, so the budget check proves nothing")
	}
}

// TestWireNamesShrinksTheStream: the point of the table. Same rows, fewer bytes, fewer frames.
func TestWireNamesShrinksTheStream(t *testing.T) {
	const n = 3000
	f := newWNFixture(t, n)
	op := wnOps()[3]
	f.plainR.reset()
	op.collect(t, f.plain)
	f.namesRec.reset()
	op.collect(t, f.names)
	if f.namesRec.inBytes*10 > f.plainR.inBytes*7 {
		t.Errorf("names stream %d bytes, inline %d: expected at least 30%% smaller", f.namesRec.inBytes, f.plainR.inBytes)
	}
	if f.namesRec.inFrames >= f.plainR.inFrames {
		t.Errorf("names stream took %d frames, inline %d", f.namesRec.inFrames, f.plainR.inFrames)
	}
	t.Logf("%d rows: inline %d B in %d frames; names %d B in %d frames", n,
		f.plainR.inBytes, f.plainR.inFrames, f.namesRec.inBytes, f.namesRec.inFrames)
}

// TestWireNamesNotSentToAPeerWithoutIt is the compatibility contract from the client's side. A
// client told the server lacks FeatWireNames -- or told nothing -- must send exactly the request
// a client without this feature sends, because an older server either refuses the flag or, on
// the ops that carry it in a trailing byte, ignores it and answers inline rows the client would
// then misread. Byte-for-byte equality with the inline client is what an older server sees.
func TestWireNamesNotSentToAPeerWithoutIt(t *testing.T) {
	const n = 300
	f := newWNFixture(t, n)
	for _, tc := range []struct {
		name  string
		attrs map[string]string
	}{
		{"not advertised", attrsWithout(f.s, FeatWireNames)},
		{"advertises nothing", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, oldRec := f.client(t, tc.attrs)
			defer old.Close()
			oldRec.keep, f.plainR.keep = true, true
			for _, op := range wnOps() {
				if tc.attrs == nil && strings.HasPrefix(op.name, "Join") {
					continue // a client told nothing does not send a join at all
				}
				oldRec.reset()
				f.plainR.reset()
				want := op.collect(t, f.plain)
				got := op.collect(t, old)
				if !slices.Equal(got, want) {
					t.Fatalf("%s: rows differ against a server without the feature", op.name)
				}
				if len(oldRec.out) != len(f.plainR.out) {
					t.Fatalf("%s: %d requests, inline client sent %d", op.name, len(oldRec.out), len(f.plainR.out))
				}
				for i := range oldRec.out {
					a, b := oldRec.out[i][8:], f.plainR.out[i][8:] // past the request id
					if !bytes.Equal(a, b) {
						t.Errorf("%s: request %d differs from the inline client's:\n got  %x\n want %x", op.name, i, a, b)
					}
				}
			}
		})
	}
}

// TestWireNamesOldClientNewServer: a request without the flag -- opQueryRawWire itself, the
// flags word without the bit, a join or top-k without the trailing byte -- gets the inline rows
// and frames it always got. The inline client's requests are those requests unchanged, so this
// checks its frames carry no trailer and its rows are inline.
func TestWireNamesOldClientNewServer(t *testing.T) {
	const n = 300
	f := newWNFixture(t, n)
	f.plainR.keep = true
	for _, op := range wnOps() {
		f.plainR.reset()
		if err := op.run(f.plain, func(row []byte) bool {
			if wire.Ad(row).Interned() {
				t.Fatalf("%s: a client that did not ask for the table got an interned row", op.name)
			}
			return true
		}); err != nil {
			t.Fatalf("%s: %v", op.name, err)
		}
		if op.name == "TopKRows" {
			continue // its frames carry group items, which wnStreamFrames does not parse
		}
		_ = wnStreamFrames(t, f.plainR, false)
		for _, fr := range f.plainR.in {
			_, status, body, ok := respHeader(fr)
			if !ok || status != stStream {
				continue
			}
			k := int(body.i32())
			for i := 0; i < k; i++ {
				body.bytesRef()
			}
			if body.err != nil || len(body.b) != 0 {
				t.Fatalf("%s: an inline frame has %d bytes past its rows", op.name, len(body.b))
			}
		}
	}
	// A plain read goes out on the original opcode, as it did before the flags word existed;
	// the names client moves it to opQueryRawWireOpts.
	f.namesRec.keep = true
	for _, c := range []struct {
		rec  *recConn
		cl   *Client
		want op
	}{{f.plainR, f.plain, opQueryRawWire}, {f.namesRec, f.names, opQueryRawWireOpts}} {
		c.rec.reset()
		wnOps()[0].collect(t, c.cl)
		if got := op(c.rec.out[0][8]); got != c.want {
			t.Errorf("plain read sent op %v, want %v", got, c.want)
		}
	}
}

// wnRows is n inline rows of the corpus as a QueryRawWireRefs read of the archive returns them.
func wnRows(tb testing.TB, f *wnFixture) [][]byte {
	tb.Helper()
	var rows [][]byte
	if err := f.plain.QueryRawWireRefsStream(context.Background(), "history", "true", wnProjection, 0, false, func(row []byte) bool {
		rows = append(rows, append([]byte(nil), row...))
		return true
	}); err != nil {
		tb.Fatal(err)
	}
	return rows
}

// TestWireNamesNoPerRowAllocations: the table costs nothing per row on either side once its
// names are known. The server's batching loop allocated nothing per row before, and must not now.
func TestWireNamesNoPerRowAllocations(t *testing.T) {
	f := newWNFixture(t, 2000)
	rows := wnRows(t, f)
	enc := newWireNameEnc(wnProjection)
	dec := newWireNameDec(wnProjection)
	frame := make([]byte, 0, 1<<20)
	pass := func() {
		frame = frame[:0]
		for _, r := range rows {
			out, _ := enc.encode(r, wireBatchBudget(), wireRowFraming)
			frame = putBytes(frame, out)
			enc.accept()
		}
		frame = enc.appendTrailer(frame)
	}
	pass() // learn the names
	if a := testing.AllocsPerRun(5, pass); a != 0 {
		t.Errorf("server encode: %.1f allocations per pass of %d rows, want 0", a, len(rows))
	}

	interned := make([][]byte, len(rows))
	for i, r := range rows {
		out, _ := enc.encode(r, wireBatchBudget(), wireRowFraming)
		interned[i] = append([]byte(nil), out...)
	}
	dec.names = append(dec.names[:0], enc.names...)
	if a := testing.AllocsPerRun(5, func() {
		for _, r := range interned {
			if _, err := dec.row(r); err != nil {
				t.Fatal(err)
			}
		}
	}); a != 0 {
		t.Errorf("client re-inline: %.1f allocations per pass of %d rows, want 0", a, len(rows))
	}
}

// The client-side cost of the table, per row, against what a consumer does today (decode the
// inline row). "reinline" is what the existing API pays to keep handing out inline rows;
// "table-decode" is a decode straight from the interned row with the stream's names.
func BenchmarkWireNamesClient(b *testing.B) {
	f := newWNFixture(b, 5000)
	rows := wnRows(b, f)
	enc := newWireNameEnc(wnProjection)
	interned := make([][]byte, len(rows))
	for i, r := range rows {
		out, _ := enc.encode(r, wireBatchBudget(), wireRowFraming)
		enc.accept()
		interned[i] = append([]byte(nil), out...)
	}
	dec := newWireNameDec(wnProjection)
	dec.names = append(dec.names[:0], enc.names...)
	run := func(name string, fn func(i int) error) {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if err := fn(i % len(rows)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	run("inline-decode", func(i int) error { _, err := wire.DecodeInline(rows[i]); return err })
	run("reinline", func(i int) error { _, err := dec.row(interned[i]); return err })
	run("reinline+decode", func(i int) error {
		r, err := dec.row(interned[i])
		if err == nil {
			_, err = wire.DecodeInline(r)
		}
		return err
	})
	run("table-decode", func(i int) error { _, err := wire.DecodeResolve(interned[i], dec.resolve); return err })
}

// The server-side cost per row of the batching loop body, plain against names.
func BenchmarkWireNamesServer(b *testing.B) {
	f := newWNFixture(b, 5000)
	rows := wnRows(b, f)
	frame := make([]byte, 0, 1<<16+1024)
	b.Run("plain", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if len(frame) > 1<<16 {
				frame = frame[:0]
			}
			frame = putBytes(frame, rows[i%len(rows)])
		}
	})
	b.Run("names", func(b *testing.B) {
		enc := newWireNameEnc(wnProjection)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if len(frame) > 1<<16 {
				frame = enc.appendTrailer(frame)[:0]
			}
			out, _ := enc.encode(rows[i%len(rows)], wireBatchBudget(), wireRowFraming)
			frame = putBytes(frame, out)
			enc.accept()
		}
	})
}

// TestWireNamesTopKGroupHeaderSpillCountsTheTrailer: a top-K group header that fits the frame's
// rows but not the trailer those rows need moves to the next frame, as one that does not fit
// the rows does.
func TestWireNamesTopKGroupHeaderSpillCountsTheTrailer(t *testing.T) {
	groups := make([]db.TopKRowsWireGroup, 6)
	for i := range groups {
		g := db.TopKRowsWireGroup{
			Values: []classad.Value{classad.NewStringValue(strings.Repeat("g", 20<<10) + fmt.Sprint(i))},
		}
		for r := 0; r < 3; r++ {
			ad, err := parser.ParseClassAd(fmt.Sprintf("[ N%d_%d_%s = 1 ]", i, r, strings.Repeat("x", 9000)))
			if err != nil {
				t.Fatal(err)
			}
			g.Rows = append(g.Rows, wire.EncodeInline(nil, ad))
		}
		groups[i] = g
	}
	frames, write := captureFrames()
	writeTopKRows(1, groups, write, newWireNameEnc(nil))
	if got := batchedFrames(t, *frames, wireBatchBudget()); got != 4*len(groups) {
		t.Fatalf("%d items in the frames, want %d", got, 4*len(groups))
	}
}

// wnTableFixture is a server over one table, with a names client and a plain one.
func wnTableFixture(tb testing.TB, fill func(tx *db.Txn)) *wnFixture {
	tb.Helper()
	cat, err := db.OpenCatalog(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	d, err := cat.CreateTable("t")
	if err != nil {
		tb.Fatal(err)
	}
	tx := d.Begin()
	fill(tx)
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	f := &wnFixture{cat: cat, s: NewServerCatalog(cat)}
	f.names, f.namesRec = f.client(tb, f.s.SessionAttrs())
	f.plain, f.plainR = f.client(tb, f.s.SessionAttrs())
	f.plain.noWireNames = true
	tb.Cleanup(func() { f.names.Close(); f.plain.Close(); f.s.Close(); cat.Close() })
	return f
}

// wnWholeStream reads table t whole through c, rendering every row, and reports what it allocated.
func wnWholeStream(tb testing.TB, c *Client) ([]string, uint64) {
	tb.Helper()
	var out []string
	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	err := c.QueryRawWireStream(context.Background(), "t", "true", nil, 0, false, func(row []byte) bool {
		out = append(out, renderRow(tb, row))
		return true
	})
	runtime.ReadMemStats(&m1)
	if err != nil {
		tb.Fatal(err)
	}
	sort.Strings(out)
	return out, m1.TotalAlloc - m0.TotalAlloc
}

// TestWireNamesTableIsBounded: names the DATA chooses -- an attribute named per row -- must not
// grow the server's table without limit. Past the bound the rows that need a new name go out
// inline, the names they interned before the refusal are undone, and the decoded stream is the
// inline stream's. Both the count bound and the byte bound
// are reached, by short names and by long ones.
func TestWireNamesTableIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rows, pad int
		capped    func(names, bytes int) bool
	}{
		// Three names a row, so the bound falls part way through a row, whose first names
		// were interned before its last was refused.
		{"count", maxStreamNames/3 + 4000, 0, func(n, _ int) bool { return n > maxStreamNames-3 }},
		{"bytes", maxStreamNameBytes/(3*390) + 2000, 380, func(_, b int) bool { return b > maxStreamNameBytes-4096 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pad := strings.Repeat("p", tc.pad)
			f := wnTableFixture(t, func(tx *db.Txn) {
				for i := 0; i < tc.rows; i++ {
					tx.NewClassAdOld(fmt.Sprint(i), fmt.Sprintf("Seq = %d\nCommon = \"x\"\nU%[2]s_%[1]d_a = 1\nU%[2]s_%[1]d_b = 2\nU%[2]s_%[1]d_c = 3", i, pad))
				}
			})
			want, plainAlloc := wnWholeStream(t, f.plain)
			f.namesRec.keep = true
			got, namesAlloc := wnWholeStream(t, f.names)
			if !slices.Equal(got, want) {
				t.Fatal("past the bound the names stream decodes differently from the inline one")
			}
			sent, sentBytes, inline := 0, 0, 0
			sentNames, inlineNames := map[string]bool{}, map[string]bool{}
			for _, fr := range f.namesRec.in {
				_, status, body, ok := respHeader(fr)
				if !ok || status != stStream {
					continue
				}
				n := int(body.i32())
				for i := 0; i < n; i++ {
					row := body.bytesRef()
					if wire.Ad(row).Interned() {
						continue
					}
					inline++
					ad, err := wire.DecodeInline(row)
					if err != nil {
						t.Fatal(err)
					}
					for _, a := range ad.Attributes {
						inlineNames[a.Name] = true
					}
				}
				k := int(body.i32())
				for i := 0; i < k; i++ {
					name := body.str()
					sent++
					sentBytes += len(name)
					sentNames[name] = true
				}
			}
			// Each row's U names are its own, so one sent for a row that went inline was interned
			// for a row that did not use it, and should have been undone.
			for name := range sentNames {
				if strings.HasPrefix(name, "U") && inlineNames[name] {
					t.Fatalf("%s was sent, but the only row carrying it went inline", name)
				}
			}
			if sent > maxStreamNames || sentBytes > maxStreamNameBytes {
				t.Errorf("the stream sent %d names, %d bytes; the bound is %d, %d", sent, sentBytes, maxStreamNames, maxStreamNameBytes)
			}
			if !tc.capped(sent, sentBytes) || inline == 0 {
				t.Errorf("the fixture did not reach the bound: %d names, %d bytes, %d inline rows", sent, sentBytes, inline)
			}
			// Memory follows the data, not its square: 23 GB for 20k rows before the bound.
			if namesAlloc > 4*plainAlloc+(64<<20) {
				t.Errorf("names stream allocated %d MB, inline %d MB", namesAlloc>>20, plainAlloc>>20)
			}
			t.Logf("%d rows: %d names (%d B) sent, %d rows inline; allocated names %d MB, inline %d MB",
				tc.rows, sent, sentBytes, inline, namesAlloc>>20, plainAlloc>>20)
		})
	}
}

// TestWireNamesBigRowGoesInline: a row too big to share a frame, whose names are all new, would be
// LARGER interned -- each first-seen name costs more in a trailer than inline -- and so could be
// refused as too large where the inline row was not. It goes inline, and its names are not kept.
func TestWireNamesBigRowGoesInline(t *testing.T) {
	val := strings.Repeat("v", 440)
	f := wnTableFixture(t, func(tx *db.Txn) {
		var b strings.Builder
		for k := 0; k < 2200; k++ {
			fmt.Fprintf(&b, "A%05d = \"%s\"\n", k, val)
		}
		tx.NewClassAdOld("big", b.String())
		for i := 0; i < 50; i++ {
			tx.NewClassAdOld(fmt.Sprint(i), fmt.Sprintf("Seq = %d\nA00001 = 1", i))
		}
	})
	want, _ := wnWholeStream(t, f.plain)
	f.namesRec.keep = true
	got, _ := wnWholeStream(t, f.names)
	if !slices.Equal(got, want) {
		t.Fatal("rows differ")
	}
	if f.namesRec.maxInFrame > f.plainR.maxInFrame+wireTrailerEmpty {
		t.Errorf("largest names frame %d bytes, largest inline frame %d", f.namesRec.maxInFrame, f.plainR.maxInFrame)
	}
	for _, fr := range wnStreamFrames(t, f.namesRec, true) {
		if len(fr.names) > 10 {
			t.Errorf("a frame sent %d names: the big row's names were kept after it went inline", len(fr.names))
		}
	}
}

// The client's bound is the server's times 16: a server of this build never meets it, and a
// stream past it is refused rather than grown.
func TestWireNamesClientBound(t *testing.T) {
	if maxClientStreamNames <= maxStreamNames || maxClientStreamNameBytes <= maxStreamNameBytes {
		t.Fatal("the client's bound must exceed the server's")
	}
	trailer := func(k int, name string) *reader {
		b := putI32(nil, int32(k))
		for i := 0; i < k; i++ {
			b = putStr(b, name)
		}
		return &reader{b: b}
	}
	d := newWireNameDec([]string{"A", "B"})
	if err := d.readNames(trailer(maxStreamNames, "n")); err != nil {
		t.Fatalf("a trailer the server may send was refused: %v", err)
	}
	if err := d.readNames(trailer(maxClientStreamNames, "n")); err == nil {
		t.Error("a table past the client's name bound was accepted")
	}
	d = newWireNameDec(nil)
	long := strings.Repeat("x", 1<<20)
	for i := 0; i < 16*4; i++ {
		if err := d.readNames(trailer(1, long)); err != nil {
			t.Fatalf("refused at %d MB, under the client's byte bound: %v", i, err)
		}
	}
	if err := d.readNames(trailer(1, long)); err == nil {
		t.Error("a table past the client's byte bound was accepted")
	}
}

// RecvStats counts one call's response, not the connection's: two streams running at once on one
// client each see their own frames, the two sum to what the connection carried, and the figure is
// the wire's -- below the bytes of the re-inlined rows the caller is handed.
func TestWireNamesRecvStatsPerCall(t *testing.T) {
	f := newWNFixture(t, 1000)
	stream := func(st *RecvStats, attrs []string) int {
		rowBytes := 0
		ctx := WithRecvStats(context.Background(), st)
		if err := f.names.QueryRawWireStream(ctx, "history", "true", attrs, 0, false, func(r []byte) bool {
			rowBytes += len(r)
			return true
		}); err != nil {
			t.Error(err)
		}
		return rowBytes
	}
	narrow := []string{"ClusterId", "Owner"}
	var soloWide, soloNarrow RecvStats
	wideRows := stream(&soloWide, wnProjection)
	stream(&soloNarrow, narrow)
	if soloWide.Bytes() >= int64(wideRows) || soloWide.Frames() < 2 {
		t.Fatalf("one stream: %d bytes in %d frames for %d bytes of rows", soloWide.Bytes(), soloWide.Frames(), wideRows)
	}

	f.namesRec.reset()
	var wide, nar RecvStats
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); stream(&wide, wnProjection) }()
	go func() { defer wg.Done(); stream(&nar, narrow) }()
	wg.Wait()
	if wide.Bytes() != soloWide.Bytes() || nar.Bytes() != soloNarrow.Bytes() {
		t.Errorf("concurrent streams counted %d and %d bytes; alone they were %d and %d",
			wide.Bytes(), nar.Bytes(), soloWide.Bytes(), soloNarrow.Bytes())
	}
	if got := wide.Bytes() + nar.Bytes(); got != int64(f.namesRec.inBytes) {
		t.Errorf("the two calls counted %d bytes, the connection carried %d", got, f.namesRec.inBytes)
	}
}

// After the first name refused for the bound the table is full, and a later row that needs a new
// name goes inline at that name: nothing interned, nothing rolled back, nothing allocated.
func TestWireNamesFullTableInternsNothing(t *testing.T) {
	enc := newWireNameEnc(nil)
	for i := 0; i < maxStreamNames-1; i++ {
		if _, ok := enc.InternName([]byte(fmt.Sprintf("Fill%d", i))); !ok {
			t.Fatal("refused under the bound")
		}
	}
	enc.accept()
	row := func(i int) []byte {
		ad, err := parser.ParseClassAd(fmt.Sprintf("[ Known = 1; New%d_a = 1; New%d_b = 2 ]", i, i))
		if err != nil {
			t.Fatal(err)
		}
		return wire.EncodeInline(nil, ad)
	}
	rows := make([][]byte, 64)
	for i := range rows {
		rows[i] = row(i)
	}
	// The row that meets the bound: interns one name, is refused at the next, rolls back.
	if out, _ := enc.encode(rows[0], 1<<16, wireRowFraming); wire.Ad(out).Interned() {
		t.Fatal("a row past the bound was interned")
	}
	enc.accept()
	if !enc.full || len(enc.names) != maxStreamNames-1 {
		t.Fatalf("after the refusal: full=%v, %d names", enc.full, len(enc.names))
	}
	allocs := testing.AllocsPerRun(5, func() {
		for _, r := range rows[1:] {
			if out, _ := enc.encode(r, 1<<16, wireRowFraming); wire.Ad(out).Interned() {
				t.Fatal("a row needing a new name was interned in a full table")
			}
			enc.accept()
		}
	})
	if allocs != 0 || len(enc.names) != maxStreamNames-1 {
		t.Errorf("a full table: %.0f allocations per pass of %d rows, %d names", allocs, len(rows)-1, len(enc.names))
	}
}

// The "too big to share a frame" test uses the frame's own per-row cost. A top-K row costs a byte
// more than a plain batch row, so a row whose interned form fits a plain frame's budget exactly is
// one byte over in a top-K frame -- and there, being no smaller than inline, it must go inline.
func TestWireNamesTopKBigRowBoundary(t *testing.T) {
	var b strings.Builder
	b.WriteString("[ ")
	for k := 0; k < 200; k++ {
		fmt.Fprintf(&b, "LongAttributeNameNumber%04d = %d; ", k, k)
	}
	b.WriteString("Z = 1 ]")
	ad, err := parser.ParseClassAd(b.String())
	if err != nil {
		t.Fatal(err)
	}
	row := wire.EncodeInline(nil, ad)
	probe := newWireNameEnc(nil)
	out, trailer := probe.encode(row, 1<<30, wireRowFraming)
	added := trailer - wireTrailerEmpty
	if len(out)+added < len(row) {
		t.Fatalf("the fixture's interned row is smaller than inline (%d+%d < %d)", len(out), added, len(row))
	}
	budget := wireRowFraming + len(out) + wireTrailerEmpty + added // fits a plain frame exactly

	if got, _ := newWireNameEnc(nil).encode(row, budget, wireRowFraming); !wire.Ad(got).Interned() {
		t.Error("at exactly the plain budget the row should still be interned")
	}

	old := WireBatchBudget
	WireBatchBudget = budget
	defer func() { WireBatchBudget = old }()
	if wireBatchBudget() != budget {
		t.Fatalf("budget %d was clamped to %d", budget, wireBatchBudget())
	}
	frames, write := captureFrames()
	writeTopKRows(1, []db.TopKRowsWireGroup{{Values: []classad.Value{classad.NewIntValue(1)}, Rows: [][]byte{row}}},
		write, newWireNameEnc(nil))
	found := false
	for _, fr := range *frames {
		_, status, body, ok := respHeader(fr)
		if !ok || status != stStream {
			continue
		}
		n := int(body.i32())
		for it := 0; it < n; it++ {
			switch body.u8() {
			case topKItemGroup:
				for nv := int(body.i32()); nv > 0; nv-- {
					if _, _, vok := readExcValue(body); !vok {
						t.Fatal("group value did not parse")
					}
				}
			case topKItemRow:
				found = true
				if wire.Ad(body.bytesRef()).Interned() {
					t.Errorf("the top-K row was sent interned, in a %d-byte frame over the %d budget and larger than inline",
						len(fr)-wireFrameHead, budget)
				}
			default:
				t.Fatal("unknown item")
			}
		}
	}
	if !found {
		t.Fatal("no frame carried the row")
	}
}

// A names stream cancelled after its first row: the client stops decoding and sends the cancel,
// the server stops short of the whole stream, every frame that did cross is whole -- rows and
// trailer to the frame's end, never half a table update -- the call's RecvStats is exactly what
// the connection carried for it, and a fresh names stream on the same connection, with a table of
// its own, decodes to the inline stream's rows.
func TestWireNamesCancelledStreamLeavesTheConnectionWhole(t *testing.T) {
	f := newWNFixture(t, 3000)
	if !f.names.sendCancel {
		t.Fatal("the fixture's server does not advertise stream cancel")
	}
	op := wnOps()[3] // QueryRawWireRefs/archive: many frames, late names
	want := op.collect(t, f.plain)
	f.namesRec.keep = true
	op.collect(t, f.names)
	full := len(wnStreamFrames(t, f.namesRec, true))

	f.namesRec.reset()
	f.namesRec.keep = true
	var st RecvStats
	ctx := WithRecvStats(context.Background(), &st)
	got := 0
	if err := f.names.QueryRawWireRefsStream(ctx, "history", "true", wnProjection, 0, false, func(row []byte) bool {
		got++
		renderRow(t, row)
		return false
	}); err != nil || got != 1 {
		t.Fatalf("got %d rows, err %v; want one and no error", got, err)
	}

	f.namesRec.mu.Lock()
	id := binary.LittleEndian.Uint64(f.namesRec.out[0][:8])
	f.namesRec.mu.Unlock()
	ended := func() bool {
		f.namesRec.mu.Lock()
		defer f.namesRec.mu.Unlock()
		for _, fr := range f.namesRec.in {
			if rid, _ := frameReqID(fr); rid == id && frameStatus(fr) == stStreamEnd {
				return true
			}
		}
		return false
	}
	deadline := time.Now().Add(10 * time.Second)
	for !ended() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !ended() {
		t.Fatal("the cancelled stream never ended")
	}

	f.namesRec.mu.Lock()
	var mine [][]byte
	sentCancel := false
	for _, fr := range f.namesRec.in {
		if rid, _ := frameReqID(fr); rid == id {
			mine = append(mine, fr)
		}
	}
	for _, req := range f.namesRec.out {
		if o, ok := frameOp(req); ok && o == opCancel {
			sentCancel = true
		}
	}
	f.namesRec.mu.Unlock()
	if !sentCancel {
		t.Error("the client stopped reading without telling the server")
	}
	var carried int64
	batches := 0
	for _, fr := range mine {
		carried += int64(len(fr))
		if frameStatus(fr) != stStream {
			continue
		}
		batches++
		_, _, body, _ := respHeader(fr)
		n := int(body.i32())
		for i := 0; i < n; i++ {
			body.bytesRef()
		}
		k := int(body.i32())
		for i := 0; i < k; i++ {
			body.str()
		}
		if body.err != nil || len(body.b) != 0 {
			t.Fatalf("a frame of the cancelled stream is not whole: err %v, %d bytes past its trailer", body.err, len(body.b))
		}
	}
	if batches >= full {
		t.Errorf("the cancelled stream sent %d batch frames, as many as the whole stream's %d", batches, full)
	}
	if st.Bytes() != carried || st.Frames() != int64(len(mine)) {
		t.Errorf("RecvStats %d frames / %d bytes; the connection carried %d / %d for the request",
			st.Frames(), st.Bytes(), len(mine), carried)
	}

	if again := op.collect(t, f.names); !slices.Equal(again, want) {
		t.Fatal("a names stream after the cancelled one decodes differently from the inline stream")
	}
}

// wnFakePeer is a client whose server is this test: it advertises every feature this build has
// and answers each request with the frames reply builds, so a test can send what no correct
// server would. Cancel frames are read and ignored.
func wnFakePeer(t *testing.T, reply func(id uint64) [][]byte) *Client {
	t.Helper()
	cconn, sconn := netPipe()
	c := NewClient(cconn, WithPeerSessionAttrs(sessionAttrsFor(serverFeatures)))
	go func() {
		for {
			req, err := sconn.ReadMsg()
			if err != nil {
				return
			}
			id, o, _, ok := reqHeader(req)
			if !ok || o == opCancel {
				continue
			}
			for _, fr := range reply(id) {
				if sconn.WriteMsg(fr) != nil {
					return
				}
			}
		}
	}()
	t.Cleanup(func() { c.Close(); _ = sconn.Close() })
	return c
}

// A names stream the client cannot read is refused with errWireNames on every op: a trailer
// whose count the frame cannot hold, and a row naming an id the stream never sent. Neither is
// something a server of this build sends.
func TestWireNamesClientRefusesAMalformedStream(t *testing.T) {
	ad, err := parser.ParseClassAd(`[ A = 1; B = "x" ]`)
	if err != nil {
		t.Fatal(err)
	}
	inlineRow := wire.EncodeInline(nil, ad)
	far := wire.NewInternTable()
	for i := 0; i < 50; i++ {
		far.Intern(fmt.Sprintf("Pad%d", i))
	}
	strayRow := wire.Encode(nil, ad, far) // ids from 50 up: never sent
	badTrailer := func(b []byte) []byte { return putI32(b, 1<<30) }
	noNames := func(b []byte) []byte { return putI32(b, 0) }

	batch := func(row []byte, trailer func([]byte) []byte) func(uint64) [][]byte {
		return func(id uint64) [][]byte {
			fr := putI32(respHead(id, stStream), 1)
			fr = trailer(putBytes(fr, row))
			return [][]byte{fr, respHead(id, stStreamEnd)}
		}
	}
	topk := func(row []byte, trailer func([]byte) []byte) func(uint64) [][]byte {
		return func(id uint64) [][]byte {
			fr := putI32(respHead(id, stStream), 2)
			fr = putI32(append(fr, topKItemGroup), 0)
			fr = putBytes(append(fr, topKItemRow), row)
			return [][]byte{trailer(fr), respHead(id, stStreamEnd)}
		}
	}
	ctx := context.Background()
	ops := []struct {
		name  string
		frame func(row []byte, trailer func([]byte) []byte) func(uint64) [][]byte
		run   func(c *Client) error
	}{
		{"QueryRawWire", batch, func(c *Client) error {
			return c.QueryRawWireStream(ctx, "t", "true", []string{"A"}, 0, false, func([]byte) bool { return true })
		}},
		{"JoinWire", batch, func(c *Client) error {
			return c.JoinWire(ctx, JoinRequest{Spec: db.JoinSpec{Kind: db.JoinCross,
				Left: db.JoinSide{Table: "a", Alias: "a"}, Right: db.JoinSide{Table: "b", Alias: "b"}}},
				false, func([]byte) bool { return true })
		}},
		{"TopKRows", topk, func(c *Client) error {
			_, err := c.TopKRowsPerGroupTable(ctx, "t", "true", TopKRowsSpec{
				GroupCols: []db.GroupCol{{Attr: "A"}}, OrderBy: []TopKOrderTerm{{Attr: "A"}}, K: 1})
			return err
		}},
	}
	for _, op := range ops {
		for _, tc := range []struct {
			name    string
			row     []byte
			trailer func([]byte) []byte
		}{{"trailer", inlineRow, badTrailer}, {"stray id", strayRow, noNames}} {
			t.Run(op.name+"/"+tc.name, func(t *testing.T) {
				c := wnFakePeer(t, op.frame(tc.row, tc.trailer))
				if err := op.run(c); !errors.Is(err, errWireNames) {
					t.Fatalf("err = %v, want errWireNames", err)
				}
			})
		}
	}
}

// A join request carrying a wire-row flag this server does not know is refused before any row,
// as opQueryRawWireOpts refuses one, so the client falls back instead of reading rows that lack it.
func TestWireNamesJoinUnknownFlagIsRefused(t *testing.T) {
	f := newWNFixture(t, 10)
	req := JoinRequest{Spec: db.JoinSpec{Kind: db.JoinCross,
		Left:  db.JoinSide{Table: "jobs", Alias: "j", Project: []string{"ClusterId"}},
		Right: db.JoinSide{Table: "starts", Alias: "s", Project: []string{"StartHost"}}}}
	send := func(flags byte) int32 {
		build := joinFrameOp(req, opJoinWire, joinLayout(0), true, false, false)
		_, ch, _, err := f.names.callStream(context.Background(), func(id uint64) []byte {
			return putU8(putU8(build(id), 0), flags)
		})
		if err != nil {
			t.Fatal(err)
		}
		// A refusal is a single frame with no stream terminator after it, so read until the
		// terminator only when the first frame is a row batch.
		_, first, _, ok := respHeader(<-ch)
		if !ok {
			t.Fatal("unparseable first frame")
		}
		if first == stStream {
			for range ch {
			}
		}
		return first
	}
	if st := send(byte(wireFlagNames)); st != stStream {
		t.Fatalf("the known flag got status %d, want rows", st)
	}
	if st := send(1 << 2); st != stBadReq {
		t.Errorf("an unknown flag got status %d, want stBadReq", st)
	}
}

// A projection naming an attribute twice seeds the table with it once, on both ends.
func TestWireNamesDuplicateProjection(t *testing.T) {
	f := newWNFixture(t, 300)
	attrs := []string{"Owner", "ClusterId", "Owner", "MemoryUsage", "ClusterId"}
	op := wnOp{name: "dup", ordered: true, run: func(c *Client, y func([]byte) bool) error {
		return c.QueryRawWireRefsStream(context.Background(), "history", "true", attrs, 0, false, y)
	}}
	if got, want := op.collect(t, f.names), op.collect(t, f.plain); !slices.Equal(got, want) {
		t.Fatal("a duplicated projection decodes differently on the names stream")
	}
}
