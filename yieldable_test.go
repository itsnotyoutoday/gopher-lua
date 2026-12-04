package lua

import (
	"testing"
)

// A Go function that yields when it can and records whether it could.
func yieldableState(t *testing.T) (*LState, *[]bool) {
	t.Helper()
	L := NewState()
	var seen []bool
	L.SetGlobal("w", L.NewFunction(func(L *LState) int {
		ok := L.CanYield()
		seen = append(seen, ok)
		if ok {
			return L.Yield()
		}
		return 0
	}))
	return L, &seen
}

func TestCanYieldAtTheTopOfACoroutine(t *testing.T) {
	L, seen := yieldableState(t)
	defer L.Close()
	if err := L.DoString(`
		function body(a)
			local x = a * 2
			local n = select('#', w())
			out = {x = x, n = n}
			return x + 1
		end`); err != nil {
		t.Fatal(err)
	}
	fn := L.GetGlobal("body").(*LFunction)
	th, _ := L.NewThread()
	st, err, _ := L.Resume(th, fn, LNumber(21))
	if st != ResumeYield || err != nil {
		t.Fatalf("first resume: %v %v", st, err)
	}
	if len(*seen) != 1 || !(*seen)[0] {
		t.Fatalf("CanYield at the top of a coroutine: %v", *seen)
	}
	st, err, rets := L.Resume(th, nil)
	if st != ResumeOK || err != nil || rets[0] != LNumber(43) {
		t.Fatalf("second resume: %v %v %v", st, err, rets)
	}
	out := L.GetGlobal("out").(*LTable)
	if out.RawGetString("x") != LNumber(42) || out.RawGetString("n") != LNumber(0) {
		t.Fatalf("state after the yield: x=%v n=%v", out.RawGetString("x"), out.RawGetString("n"))
	}
	if !th.ResetThread() {
		t.Fatal("a finished thread is not reusable")
	}
	st, err, rets = L.Resume(th, fn, LNumber(1))
	if st != ResumeYield || err != nil {
		t.Fatalf("reused thread: %v %v %v", st, err, rets)
	}
	if st, err, rets = L.Resume(th, nil); st != ResumeOK || rets[0] != LNumber(3) {
		t.Fatalf("reused thread end: %v %v %v", st, err, rets)
	}
}

func TestCanYieldIsFalseAcrossGoCalls(t *testing.T) {
	for name, src := range map[string]string{
		"main chunk": `w()`,
		"pcall":      `return function() pcall(w) end`,
		"sort":       `return function() local t = {3, 1, 2}; table.sort(t, function(a, b) w(); return a < b end) end`,
		"metamethod": `return function() local t = setmetatable({}, {__index = function() w(); return 1 end}); return t.x end`,
		"iterator":   `return function() for _ in function(_, i) w(); if not i then return 1 end end do end end`,
		"gsub":       `return function() return (("ab"):gsub(".", function(c) w(); return c end)) end`,
	} {
		t.Run(name, func(t *testing.T) {
			L, seen := yieldableState(t)
			defer L.Close()
			if name == "main chunk" {
				if err := L.DoString(src); err != nil {
					t.Fatal(err)
				}
			} else {
				fn, err := L.LoadString(src)
				if err != nil {
					t.Fatal(err)
				}
				L.Push(fn)
				L.Call(0, 1)
				body := L.Get(-1).(*LFunction)
				L.Pop(1)
				th, _ := L.NewThread()
				st, err, _ := L.Resume(th, body)
				if st != ResumeOK || err != nil {
					t.Fatalf("resume: %v %v", st, err)
				}
				if L.GetTop() != 0 {
					t.Fatalf("stack left: %d", L.GetTop())
				}
			}
			if len(*seen) == 0 {
				t.Fatal("w was not called")
			}
			for _, ok := range *seen {
				if ok {
					t.Fatalf("CanYield true inside a Go call: %v", *seen)
				}
			}
		})
	}
}

func TestResetThreadRefusesAThreadThatFailed(t *testing.T) {
	L := NewState()
	defer L.Close()
	fn, err := L.LoadString(`local function f() error("boom") end f()`)
	if err != nil {
		t.Fatal(err)
	}
	th, _ := L.NewThread()
	if st, _, _ := L.Resume(th, fn); st != ResumeError {
		t.Fatalf("status %v", st)
	}
	if th.ResetThread() {
		t.Fatal("a thread an error left mid-stack was reset")
	}
}
