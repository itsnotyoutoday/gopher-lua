package lua

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

var hookEventNames = [...]string{HookCall: "call", HookReturn: "return", HookLine: "line"}

// recordHook installs a hook recording "event:line" strings.
func recordHook(L *LState, mask HookMask) *[]string {
	var evs []string
	L.SetHook(func(L *LState, ev HookEvent, line int) HookAction {
		evs = append(evs, fmt.Sprintf("%s:%d", hookEventNames[ev], line))
		return HookContinue
	}, mask)
	return &evs
}

func TestHookLineEvents(t *testing.T) {
	L := NewState()
	defer L.Close()
	evs := recordHook(L, MaskLine|MaskCall|MaskReturn)
	src := `local function f(x)
  return x + 1
end
local a = 1
for i = 1, 2 do
  a = f(a)
end
while a < 5 do a = a + 1 end
return a`
	if err := L.DoString(src); err != nil {
		t.Fatal(err)
	}
	want := []string{
		// the closure is made on line 1; for-loops jump back to their "for" line
		"call:1", "line:1", "line:4", "line:5",
		"line:6", "call:2", "line:2", "return:2", "line:5",
		// back from f on line 6: no new line event
		"line:6", "call:2", "line:2", "return:2", "line:5",
		// a backward jump to the same line is a new line event
		"line:8", "line:8", "line:8",
		"line:9", "return:9",
	}
	if !reflect.DeepEqual(*evs, want) {
		t.Fatalf("events\n got %v\nwant %v", *evs, want)
	}
	if v := L.Get(-1); v != LNumber(5) {
		t.Fatalf("result %v", v)
	}
}

// TestHookCallReturnBalance checks calls and returns pair up through tail calls, recursion, Go
// functions in between and errors caught by pcall.
func TestHookCallReturnBalance(t *testing.T) {
	L := NewState()
	defer L.Close()
	depth, maxDepth, calls := 0, 0, 0
	L.SetHook(func(L *LState, ev HookEvent, line int) HookAction {
		switch ev {
		case HookCall:
			depth++
			calls++
			if depth > maxDepth {
				maxDepth = depth
			}
		case HookReturn:
			depth--
		}
		return HookContinue
	}, MaskCall|MaskReturn)
	src := `
local function fact(n) if n <= 1 then return 1 end return n * fact(n - 1) end
local function loop(n, acc) if n == 0 then return acc end return loop(n - 1, acc + 1) end
local function bad() error("boom") end
local t = setmetatable({}, {__index = function(t, k) return k .. "!" end})
assert(fact(5) == 120)
assert(loop(100, 0) == 100)
assert(not pcall(bad))
assert(t.x == "x!")
assert(select(2, pcall(function() return tostring(1) end)) == "1")
return string.gsub("abc", "%w", function(c) return c:upper() end)`
	if err := L.DoString(src); err != nil {
		t.Fatal(err)
	}
	// bad's frame is unwound by its error: no return event for it
	if depth != 1 {
		t.Fatalf("depth after run = %d, want 1 (only the frame unwound by the error)", depth)
	}
	if maxDepth < 6 {
		t.Fatalf("max depth %d: recursion not seen", maxDepth)
	}
	// main + 5 fact + 101 loop + bad + __index + anon + 3 gsub callbacks
	if calls != 1+5+101+1+1+1+3 {
		t.Fatalf("calls = %d", calls)
	}
}

// TestHookInstalledMidRun checks a frame already running when the hook is installed raises no
// return event.
func TestHookInstalledMidRun(t *testing.T) {
	L := NewState()
	defer L.Close()
	var evs *[]string
	L.SetGlobal("install", L.NewFunction(func(L *LState) int {
		evs = recordHook(L, MaskCall|MaskReturn|MaskLine)
		return 0
	}))
	if err := L.DoString("local function g() return 1 end\ninstall()\nlocal x = g()\nreturn x"); err != nil {
		t.Fatal(err)
	}
	// main was running when the hook came: line events only, from the instruction after install()
	want := []string{"line:3", "call:1", "line:1", "return:1", "line:4"}
	if !reflect.DeepEqual(*evs, want) {
		t.Fatalf("events\n got %v\nwant %v", *evs, want)
	}
}

// TestHookNotRecursive checks the hook may run Lua without raising events.
func TestHookNotRecursive(t *testing.T) {
	L := NewState()
	defer L.Close()
	n := 0
	if err := L.DoString(`function watch() local s = 0 for i = 1, 3 do s = s + i end return s end`); err != nil {
		t.Fatal(err)
	}
	L.SetHook(func(L *LState, ev HookEvent, line int) HookAction {
		n++
		// on the same thread
		if err := L.CallByParam(P{Fn: L.GetGlobal("watch"), NRet: 1, Protect: true}); err != nil {
			t.Fatal(err)
		}
		if v := L.Get(-1); v != LNumber(6) {
			t.Fatalf("watch = %v", v)
		}
		L.Pop(1)
		// and on a new thread
		th, _ := L.NewThread()
		if err := th.CallByParam(P{Fn: L.GetGlobal("watch"), NRet: 1, Protect: true}); err != nil {
			t.Fatal(err)
		}
		return HookContinue
	}, MaskLine)
	if err := L.DoString("local a = 1\nlocal b = 2\nreturn a + b"); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("hook ran %d times, want 3", n)
	}
	if v := L.Get(-1); v != LNumber(3) {
		t.Fatalf("result %v", v)
	}
}

// TestHookInspect checks the debug API inside a hook sees the line about to run and the active
// locals, and that SetLocal works.
func TestHookInspect(t *testing.T) {
	L := NewState()
	defer L.Close()
	var frames []DebugFrame
	var locals []string
	L.SetHook(func(L *LState, ev HookEvent, line int) HookAction {
		if ev != HookLine || line != 3 {
			return HookContinue
		}
		frames = L.DebugFrames()
		dbg, ok := L.GetStack(0)
		if !ok {
			t.Fatal("GetStack(0)")
		}
		if _, err := L.GetInfo("Slnf", dbg, LNil); err != nil {
			t.Fatal(err)
		}
		if dbg.CurrentLine != 3 || dbg.Source != "<string>" {
			t.Fatalf("GetInfo: %+v", dbg)
		}
		for i := 1; ; i++ {
			name, v := L.GetLocal(dbg, i)
			if name == "" || name == "(*temporary)" {
				break
			}
			locals = append(locals, fmt.Sprintf("%s=%v", name, v))
		}
		if name := L.SetLocal(dbg, 1, LNumber(40)); name != "x" {
			t.Fatalf("SetLocal = %q", name)
		}
		fn := dbg.frame.Fn
		if name, v := L.GetUpvalue(fn, 1); name != "k" || v != LNumber(2) {
			t.Fatalf("GetUpvalue = %q %v", name, v)
		}
		return HookContinue
	}, MaskLine)
	src := `local k = 2
function inner(x) local y = x * k
  return x + y
end
local r = inner(1)
return r`
	if err := L.DoString(src); err != nil {
		t.Fatal(err)
	}
	if v := L.Get(-1); v != LNumber(40+2) {
		t.Fatalf("result %v (SetLocal not applied?)", v)
	}
	if strings.Join(locals, ",") != "x=1,y=2" {
		t.Fatalf("locals %v", locals)
	}
	if len(frames) != 2 || frames[0].Line != 3 || frames[0].LineDefined != 2 || frames[0].Name != "inner" ||
		frames[1].Line != 5 || frames[1].LineDefined != 0 || frames[1].Level != 1 {
		t.Fatalf("frames %+v", frames)
	}
}

// runHookedCoroutine runs fn's body in a coroutine of a fresh state, hook-yielding at every
// event the pause predicate accepts, and resumes it until it ends; it returns the results and
// the number of pauses.
func runHookedCoroutine(t *testing.T, src string, mask HookMask, pause func(ev HookEvent, line int) bool) ([]LValue, int, error) {
	t.Helper()
	L := NewState()
	defer L.Close()
	if err := L.DoString(src); err != nil {
		t.Fatal(err)
	}
	fn := L.GetGlobal("main").(*LFunction)
	co, _ := L.NewThread()
	if pause != nil {
		L.SetHook(func(L *LState, ev HookEvent, line int) HookAction {
			// only the host's coroutine: coroutines the script makes run on
			if L == co && pause(ev, line) && L.CanYield() {
				return HookYield
			}
			return HookContinue
		}, mask)
	}
	pauses := 0
	args := []LValue{LNumber(3), LNumber(7), LNumber(8)}
	for {
		st, err, vals := L.Resume(co, fn, args...)
		switch st {
		case ResumeError:
			return nil, pauses, err
		case ResumeOK:
			return vals, pauses, nil
		}
		if len(vals) != 1 || vals[0] != LNil {
			t.Fatalf("hook-yield values %v", vals)
		}
		pauses++
		// values passed to a hook-yielded coroutine are discarded
		args = []LValue{LString("junk"), LString("junk2")}
	}
}

const hookYieldSrc = `
local function g(...) local s = 0 for i, v in ipairs({...}) do s = s + v * i end return s, select('#', ...) end
local function f() return 10, 20 end
local function pair(x, y)
  return x, y
end
local function deep(n)
  if n == 0 then
    local a, b = f(), g(1, 2, 3)
    return a, b
  end
  local p, q = deep(n - 1)
  return p + n, q * 2
end
function main(n, ...)
  local acc = {}
  for i = 1, n do
    local a, b = f(), g(i, i + 1, ...)
    acc[#acc + 1] = a + b * 2 + (i > 1 and acc[i - 1] or 0)
  end
  local x, y = deep(4)
  local t = {pair(x, y)}
  local s = coroutine.wrap(function(a) local r = a + 1; r = r + coroutine.yield(r); return r * 2 end)
  local w1 = s(1)
  local w2 = s(5)
  return x, y, #t, w1, w2, table.concat(acc, ","), pair(f())
end`

func TestHookYieldMatchesUnhooked(t *testing.T) {
	want, n, err := runHookedCoroutine(t, hookYieldSrc, 0, nil)
	if err != nil || n != 0 {
		t.Fatal(err, n)
	}
	cases := []struct {
		name  string
		mask  HookMask
		pause func(HookEvent, int) bool
	}{
		{"every line", MaskLine, func(HookEvent, int) bool { return true }},
		{"every event", MaskLine | MaskCall | MaskReturn, func(HookEvent, int) bool { return true }},
		{"calls only", MaskCall, func(HookEvent, int) bool { return true }},
		{"returns only", MaskReturn, func(HookEvent, int) bool { return true }},
		{"multi-assign lines", MaskLine | MaskReturn, func(ev HookEvent, line int) bool {
			return line == 9 || line == 10 || line == 18 || line == 5
		}},
	}
	for _, c := range cases {
		got, pauses, err := runHookedCoroutine(t, hookYieldSrc, c.mask, c.pause)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if pauses == 0 {
			t.Fatalf("%s: never paused", c.name)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %v want %v", c.name, got, want)
		}
	}
}

// TestHookYieldEventsOnce checks a hook-yield neither repeats nor drops an event.
func TestHookYieldEventsOnce(t *testing.T) {
	src := `function main(n)
  local function f() return 1 end
  local x = f()
  return x + n
end`
	collect := func(yield bool) []string {
		L := NewState()
		defer L.Close()
		if err := L.DoString(src); err != nil {
			t.Fatal(err)
		}
		var evs []string
		L.SetHook(func(L *LState, ev HookEvent, line int) HookAction {
			evs = append(evs, fmt.Sprintf("%s:%d", hookEventNames[ev], line))
			if yield {
				return HookYield
			}
			return HookContinue
		}, MaskLine|MaskCall|MaskReturn)
		co, _ := L.NewThread()
		fn := L.GetGlobal("main").(*LFunction)
		for {
			st, err, vals := L.Resume(co, fn, LNumber(1))
			if st == ResumeError {
				t.Fatal(err)
			}
			if st == ResumeOK {
				if vals[0] != LNumber(2) {
					t.Fatalf("result %v", vals)
				}
				return evs
			}
		}
	}
	plain, yielded := collect(false), collect(true)
	if !reflect.DeepEqual(plain, yielded) {
		t.Fatalf("events\n plain   %v\n yielded %v", plain, yielded)
	}
}

func TestHookYieldThenError(t *testing.T) {
	src := `function main(n)
  local t = nil
  local a = n + 1
  return t.x + a
end`
	_, pauses, err := runHookedCoroutine(t, src, MaskLine, func(HookEvent, int) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "attempt to index") {
		t.Fatalf("err = %v", err)
	}
	if pauses != 3 {
		t.Fatalf("pauses = %d", pauses)
	}
}

// TestHookYieldNotYieldable checks HookYield is ignored where the thread cannot yield: the main
// state, and a Lua function called from Go (pcall) inside a coroutine.
func TestHookYieldNotYieldable(t *testing.T) {
	L := NewState()
	defer L.Close()
	n := 0
	L.SetHook(func(L *LState, ev HookEvent, line int) HookAction {
		n++
		return HookYield
	}, MaskLine)
	if err := L.DoString("local a = 1\nreturn a + 1"); err != nil {
		t.Fatal(err)
	}
	if n != 2 || L.Get(-1) != LNumber(2) {
		t.Fatalf("n=%d result=%v", n, L.Get(-1))
	}

	src := `function main(n)
  local ok, v = pcall(function()
    return n * 2
  end)
  return v
end`
	pausedLines := map[int]bool{}
	got, pauses, err := runHookedCoroutine(t, src, MaskLine, func(ev HookEvent, line int) bool {
		pausedLines[line] = true
		return true
	})
	if err != nil || got[0] != LNumber(6) {
		t.Fatal(err, got)
	}
	// lines 2 and 5 pause; line 3 runs under pcall (not yieldable)
	if pauses != 2 || !pausedLines[3] {
		t.Fatalf("pauses = %d (lines %v)", pauses, pausedLines)
	}
}

// TestHookYieldInnerCoroutine checks a hook-yield in a coroutine resumed by Lua code suspends that
// inner coroutine: its resumer sees a yield of no values.
func TestHookYieldInnerCoroutine(t *testing.T) {
	L := NewState()
	defer L.Close()
	src := `
inner = coroutine.create(function(a)
  local b = a + 1
  return b * 2
end)
function main()
  local results = {}
  local arg = 5
  while coroutine.status(inner) ~= "dead" do
    local ok, v = coroutine.resume(inner, arg)
    results[#results + 1] = tostring(ok) .. ":" .. tostring(v)
    arg = "junk"
  end
  return table.concat(results, " ")
end`
	if err := L.DoString(src); err != nil {
		t.Fatal(err)
	}
	inner := L.GetGlobal("inner").(*LState)
	L.SetHook(func(L *LState, ev HookEvent, line int) HookAction {
		if L == inner && L.CanYield() {
			return HookYield
		}
		return HookContinue
	}, MaskLine)
	if err := L.DoString("return main()"); err != nil {
		t.Fatal(err)
	}
	// inner pauses on lines 3 and 4 (a hook-yield yields no value); the 3rd resume runs it to the
	// end, its "junk" argument discarded
	if got := L.Get(-1).String(); got != "true:nil true:nil true:12" {
		t.Fatalf("got %q", got)
	}
}

// TestHookYieldWrapInsideHostCoroutine checks a hook-yield of a coroutine.wrap function the host's
// coroutine runs: the wrap call returns no values, and calling it again continues it.
func TestHookYieldWrapInsideHostCoroutine(t *testing.T) {
	L := NewState()
	defer L.Close()
	src := `function main()
  local w = coroutine.wrap(function(a)
    local b = a * 10
    return b + 1
  end)
  local out = {}
  local function pack(...) return select('#', ...) .. ":" .. tostring((...)) end
  for i = 1, 3 do
    out[i] = pack(w(4))
  end
  return table.concat(out, " ")
end`
	if err := L.DoString(src); err != nil {
		t.Fatal(err)
	}
	co, _ := L.NewThread()
	L.SetHook(func(th *LState, ev HookEvent, line int) HookAction {
		if th != co && th != L && th.CanYield() {
			return HookYield // the wrap coroutine: pause on its lines 3 and 4
		}
		return HookContinue
	}, MaskLine)
	st, err, vals := L.Resume(co, L.GetGlobal("main").(*LFunction))
	if err != nil || st != ResumeOK {
		t.Fatal(st, err)
	}
	// two pauses (no values), then the wrap function returns 41 (one value)
	if got := vals[0].String(); got != "0:nil 0:nil 1:41" {
		t.Fatalf("got %q", got)
	}
}

func TestHookContextCancel(t *testing.T) {
	L := NewState()
	defer L.Close()
	ctx, cancel := context.WithCancel(context.Background())
	L.SetContext(ctx)
	n := 0
	L.SetHook(func(L *LState, ev HookEvent, line int) HookAction {
		n++
		if n == 100 {
			cancel()
		}
		return HookContinue
	}, MaskLine)
	err := L.DoString("local i = 0\nwhile true do\n i = i + 1\nend")
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("err = %v", err)
	}
}

func TestHookRemove(t *testing.T) {
	L := NewState()
	defer L.Close()
	evs := recordHook(L, MaskLine)
	if fn, mask := L.Hook(); fn == nil || mask != MaskLine {
		t.Fatal("Hook()")
	}
	L.SetHook(nil, 0)
	if fn, _ := L.Hook(); fn != nil {
		t.Fatal("hook not removed")
	}
	if err := L.DoString("local a = 1\nreturn a"); err != nil {
		t.Fatal(err)
	}
	if len(*evs) != 0 {
		t.Fatalf("events after removal: %v", *evs)
	}
}

const hookBenchSrc = `
local function fib(n) if n < 2 then return n end return fib(n - 1) + fib(n - 2) end
local s = 0
for i = 1, 20000 do s = s + i % 7 end
return fib(18) + s`

func benchScript(b *testing.B, hook bool) {
	L := NewState()
	defer L.Close()
	fn, err := L.LoadString(hookBenchSrc)
	if err != nil {
		b.Fatal(err)
	}
	if hook {
		L.SetHook(func(L *LState, ev HookEvent, line int) HookAction { return HookContinue }, MaskLine|MaskCall|MaskReturn)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		if err := L.PCall(0, 1, nil); err != nil {
			b.Fatal(err)
		}
		L.Pop(1)
	}
}

// BenchmarkHookOff measures the VM with no hook installed (the cost of the nil check);
// BenchmarkHookOn with a hook that does nothing.
func BenchmarkHookOff(b *testing.B) { benchScript(b, false) }
func BenchmarkHookOn(b *testing.B)  { benchScript(b, true) }
