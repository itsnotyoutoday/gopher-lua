package lua

import (
	"testing"
)

// A Go function that yields: resumed with fewer values than the script takes, the rest are nil,
// and with more, the extra ones are dropped, as Lua adjusts any call's results.
func TestResumeAdjustsToTheResultsTaken(t *testing.T) {
	L := NewState()
	defer L.Close()
	L.SetGlobal("w", L.NewFunction(func(L *LState) int { return L.Yield() }))
	if err := L.DoString(`
		function body()
			local a = w()
			local s1 = tostring(a)
			local b, c, d = w()
			local s2 = tostring(b) .. tostring(c) .. tostring(d) .. type(d)
			local e = w()
			local f, g = 7, 8
			local n = select('#', w())
			local t = {w()}
			local function tail() return w() end
			local h, i = tail()
			return s1, s2, e, f, g, n, #t, h, i
		end`); err != nil {
		t.Fatal(err)
	}
	fn := L.GetGlobal("body").(*LFunction)
	th, _ := L.NewThread()
	resumes := [][]LValue{
		nil,                                   // a: nothing given
		{LNumber(1)},                          // b, c, d from one value
		{LNumber(5), LNumber(6), LNumber(99)}, // e: extras dropped, f and g untouched
		{LNumber(1), LNumber(2), LNumber(3)},  // select('#') sees all three
		{LNumber(1), LNumber(2)},              // {w()} takes both
		{LString("x")},                        // a tail call: h, i
	}
	st, err, _ := L.Resume(th, fn)
	for i, vals := range resumes {
		if st != ResumeYield || err != nil {
			t.Fatalf("before resume %d: %v %v", i, st, err)
		}
		var rets []LValue
		st, err, rets = L.Resume(th, nil, vals...)
		if i == len(resumes)-1 {
			if st != ResumeOK || err != nil {
				t.Fatalf("end: %v %v", st, err)
			}
			want := []string{"nil", "1nilnilnil", "5", "7", "8", "3", "2", "x", "nil"}
			if len(rets) != len(want) {
				t.Fatalf("returned %v", rets)
			}
			for j, w := range want {
				if rets[j].String() != w {
					t.Errorf("result %d: %s, want %s", j+1, rets[j], w)
				}
			}
		}
	}
}

// The same through coroutine.resume and coroutine.wrap.
func TestCoroutineResumeAdjustsToTheResultsTaken(t *testing.T) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		local co = coroutine.create(function()
			local a = coroutine.yield()
			local b, c = coroutine.yield()
			return tostring(a) .. " " .. tostring(b) .. " " .. tostring(c)
		end)
		coroutine.resume(co)
		coroutine.resume(co)
		local _, r = coroutine.resume(co, 1)
		assert(r == "nil 1 nil", r)
		local f = coroutine.wrap(function()
			local x, y = coroutine.yield()
			return type(x) .. type(y)
		end)
		f()
		assert(f() == "nilnil")
	`); err != nil {
		t.Fatal(err)
	}
}
