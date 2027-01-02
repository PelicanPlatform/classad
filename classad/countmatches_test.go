package classad

import "testing"

// TestCountMatches covers countMatches / evalInEachContext, the functions HTCondor
// generates for heterogeneous custom-resource (GPU) matchmaking: arg0 is evaluated
// in the scope of each nested ad in the arg1 list. countMatches counts the
// boolean-true results without propagating undefined/error; evalInEachContext
// returns the list of per-ad results.
func TestCountMatches(t *testing.T) {
	slot := `[
		AvailableGPUs = { GPUs_tag1, GPUs_tag2, GPUs_tag3 };
		GPUs_tag1 = [ Capability = 4.0; GlobalMemoryMb = 8000 ];
		GPUs_tag2 = [ Capability = 5.5; GlobalMemoryMb = 16000 ];
		GPUs_tag3 = [ Capability = 8.0; GlobalMemoryMb = 40000 ];
		RequireGPUs = Capability > 4;
		RequestGPUs = 2
	]`
	ad, err := Parse(slot)
	if err != nil {
		t.Fatal(err)
	}
	intCases := []struct {
		expr string
		want int64
	}{
		{`countMatches(Capability > 4, AvailableGPUs)`, 2},          // 5.5, 8.0
		{`countMatches(Capability >= 4.0, AvailableGPUs)`, 3},       // all
		{`countMatches(GlobalMemoryMb >= 16000, AvailableGPUs)`, 2}, // 16000, 40000
		{`countMatches(Capability > 100, AvailableGPUs)`, 0},        // none
		{`countMatches(MY.RequireGPUs, AvailableGPUs)`, 2},          // attr ref -> bound expr Capability > 4
		{`countMatches(Undef, AvailableGPUs)`, 0},                   // unbound projection -> not counted
		{`countMatches(Capability > 4, DoesNotExist)`, 0},           // undefined list -> 0, not error
		// The generated matchmaking shape: enough GPUs satisfy the requirement.
		{`countMatches(MY.RequireGPUs, AvailableGPUs) >= RequestGPUs`, 1}, // true == 1 (bool-equiv)
	}
	for _, tc := range intCases {
		expr, err := ParseExpr(tc.expr)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.expr, err)
		}
		v := expr.Eval(ad)
		if b, ok := v.BoolValue(); ok == nil { // the >= case yields a boolean
			got := int64(0)
			if b {
				got = 1
			}
			if got != tc.want {
				t.Errorf("%s => %v, want %d", tc.expr, v, tc.want)
			}
			continue
		}
		got, gerr := v.IntValue()
		if gerr != nil || got != tc.want {
			t.Errorf("%s => %v, want %d", tc.expr, v, tc.want)
		}
	}

	// evalInEachContext returns the list of per-ad projections; sum/max fold over it.
	for _, tc := range []struct {
		expr string
		want float64
	}{
		{`sum(evalInEachContext(Capability, AvailableGPUs))`, 17.5},
		{`max(evalInEachContext(Capability, AvailableGPUs))`, 8.0},
		{`min(evalInEachContext(GlobalMemoryMb, AvailableGPUs))`, 8000},
	} {
		expr, err := ParseExpr(tc.expr)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.expr, err)
		}
		v := expr.Eval(ad)
		f, ferr := v.RealValue()
		if ferr != nil {
			if i, ierr := v.IntValue(); ierr == nil {
				f = float64(i)
			} else {
				t.Errorf("%s => %v (not numeric)", tc.expr, v)
				continue
			}
		}
		if f != tc.want {
			t.Errorf("%s => %v, want %v", tc.expr, v, tc.want)
		}
	}
}

// TestCountMatchesNamesBothAds checks expressions over a slot's devices that also name
// attributes of the slot or the job. Every want is what HTCondor 26.2's libclassad gives
// for the expression evaluated as an attribute of job in a match with slot.
func TestCountMatchesNamesBothAds(t *testing.T) {
	const jobText = `[
		RequireGPUs = GlobalMemoryMb >= GPUsMinMemory; GPUsMinMemory = 10000; Both = "job"; JobOnly = 7;
		Computed = GPUsMinMemory + 1; ComputedT = TARGET.SlotOnly;
		ByBoth = GlobalMemoryMb >= GPUsMinMemory && SlotOnly == 5;
		MyList = { N1, N2 }; N1 = [ K = 1 ]; N2 = [ K = 2 ]
	]`
	const slotText = `[
		AvailableGPUs = { G1, G2 };
		G1 = [ Capability = 4; GlobalMemoryMb = 8000; WantsJob = GPUsMinMemory ];
		G2 = [ Capability = 8; GlobalMemoryMb = 16000; WantsJob = TARGET.GPUsMinMemory ];
		Inline = { [ Capability = 1 ] }; SlotOnly = 5; Both = "slot";
		SlotCount = countMatches(Capability > JobOnly, AvailableGPUs)
	]`
	for _, tc := range []struct {
		expr string
		want int64
	}{
		{`countMatches(MY.RequireGPUs, TARGET.AvailableGPUs)`, 1},
		{`countMatches(GlobalMemoryMb >= GPUsMinMemory, TARGET.AvailableGPUs)`, 1},
		// MY is the device, which has no GPUsMinMemory; TARGET is the job.
		{`countMatches(GlobalMemoryMb >= MY.GPUsMinMemory, TARGET.AvailableGPUs)`, 0},
		{`countMatches(GlobalMemoryMb >= TARGET.GPUsMinMemory, TARGET.AvailableGPUs)`, 1},
		{`countMatches(MY.ByBoth, TARGET.AvailableGPUs)`, 1},
		// The slot is searched before the job.
		{`countMatches(Both == "slot", TARGET.AvailableGPUs)`, 2},
		{`countMatches(TARGET.Both == "job", TARGET.AvailableGPUs)`, 2},
		// Ads in the job's own list see the job first, then the slot.
		{`countMatches(Both == "job", MyList)`, 2},
		{`countMatches(TARGET.Both == "slot", MyList)`, 2},
		{`sum(evalInEachContext(0 + GPUsMinMemory, TARGET.AvailableGPUs))`, 20000},
		{`sum(evalInEachContext(0 + SlotOnly, TARGET.AvailableGPUs))`, 10},
		{`sum(evalInEachContext(0 + TARGET.SlotOnly, TARGET.AvailableGPUs))`, 0},
		{`sum(evalInEachContext(0 + Computed, TARGET.AvailableGPUs))`, 20002},
		// Found in the job, so evaluated there, where TARGET is the slot again.
		{`sum(evalInEachContext(0 + ComputedT, TARGET.AvailableGPUs))`, 10},
		{`sum(evalInEachContext(0 + MY.Capability, TARGET.AvailableGPUs))`, 12},
		{`sum(evalInEachContext(0 + Missing, TARGET.AvailableGPUs))`, 0},
		{`sum(evalInEachContext(0 + WantsJob, TARGET.AvailableGPUs))`, 20000},
		{`sum(evalInEachContext(0 + GPUsMinMemory, TARGET.Inline))`, 10000},
		{`sum(evalInEachContext(0 + JobOnly, MyList))`, 14},
		{`sum(evalInEachContext(SlotOnly + K, {[K = 1], [K = 2]}))`, 13},
		{`TARGET.SlotCount`, 1},
	} {
		t.Run(tc.expr, func(t *testing.T) {
			job, err := Parse(jobText)
			if err != nil {
				t.Fatal(err)
			}
			slot, err := Parse(slotText)
			if err != nil {
				t.Fatal(err)
			}
			expr, err := ParseExpr(tc.expr)
			if err != nil {
				t.Fatal(err)
			}
			check := func(how string, v Value) {
				t.Helper()
				if got, err := v.IntValue(); err != nil || got != tc.want {
					t.Errorf("%s: got %v, want %d", how, v, tc.want)
				}
			}
			// TARGET.SlotCount needs the slot to see the job, which
			// EvalWithContext does not provide.
			if tc.expr != `TARGET.SlotCount` {
				check("EvalWithContext", expr.EvalWithContext(job, slot))
			}
			job.InsertExpr("X", expr)
			check("MatchClassAd", NewMatchClassAd(job, slot).EvaluateAttrLeft("X"))
		})
	}
}

// TestCountMatchesCycle checks that an attribute reached again from inside a nested ad is
// an error, as any other cyclic reference is.
func TestCountMatchesCycle(t *testing.T) {
	ad, err := Parse(`[ A = countMatches(A > 1, L); L = { [ K = 1 ] } ]`)
	if err != nil {
		t.Fatal(err)
	}
	if v := ad.EvaluateAttr("A"); !v.IsError() {
		t.Errorf("A = %v, want error", v)
	}
}
