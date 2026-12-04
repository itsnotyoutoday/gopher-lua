package lua

// Debug hook: a Go function the VM calls on function entry, function return and new source lines,
// for a debugger (WaypointMU's). See SetHook.

// HookEvent says why the hook was called.
type HookEvent int

const (
	// HookCall: a Lua function starts executing (its first instruction is about to run). Tail
	// calls report a call for the callee after a return for the caller.
	HookCall HookEvent = iota
	// HookReturn: a Lua function is about to return (its OP_RETURN, or an OP_TAILCALL that
	// replaces it, is about to run); its locals are still intact.
	HookReturn
	// HookLine: the VM is about to run the first instruction of a new source line, re-run a line
	// by jumping backwards, or start a function.
	HookLine
)

// HookMask selects the events a hook receives.
type HookMask uint8

const (
	MaskCall HookMask = 1 << iota
	MaskReturn
	MaskLine
)

// HookAction is what a hook asks the VM to do next.
type HookAction int

const (
	// HookContinue: run on.
	HookContinue HookAction = iota
	// HookYield: suspend the running coroutine before the instruction the event is about, as a
	// yield of no values would (the parent's Resume returns ResumeYield). Resuming it continues
	// at that same instruction and delivers the events of that position the hook has not seen
	// yet; the values passed to that resume are discarded, because the suspended frame's
	// registers are live. Ignored (HookContinue) when the running state cannot yield: it is not
	// a coroutine, or a Lua call made from Go lies in between (see CanYield, which the hook may
	// call to know beforehand).
	HookYield
)

// HookFunc is a debug hook. L is the running thread (a coroutine, or the main state); line is the
// source line of the instruction about to run (for HookReturn, the line of the return).
type HookFunc func(L *LState, ev HookEvent, line int) HookAction

type hookState struct {
	fn      HookFunc
	mask    HookMask
	running bool // the hook is running: no event fires on any thread of the state
}

// frame hook states (callFrame.hookState)
const (
	frameUnseen  uint8 = iota // the hook has not seen the frame yet
	frameEntered              // seen at its first instruction: a call event fired, a return will
	frameAdopted              // already running when the hook first saw it: no call, no return
)

const (
	pendCall uint8 = 1 << iota
	pendLine
	pendReturn
)

// SetHook installs fn as the debug hook of this state and of every coroutine of it (threads share
// the hook through their global state, whenever they were made), receiving the events mask
// selects; a nil fn or an empty mask removes the hook. With no hook the VM pays one nil check per
// instruction.
//
// What the hook sees:
//   - only Lua functions: Go functions (IsG), and the Lua code a hook itself runs, raise no event;
//   - events are relative to the moment the hook is installed: a function already running then
//     raises line events but neither a call nor a return event, so calls and returns stay
//     balanced;
//   - a function left by an error (raised by it or by anything it called) raises no return
//     event: a debugger tracking depth resynchronises with DebugFrames, or treats the error
//     reported by the protected call as the returns of the frames above it;
//   - a coroutine that yields does not return: its frames' returns come when it ends, if it is
//     resumed again.
//
// While the hook runs, hooks are disabled on every thread of the state, so it may call Lua
// (PCall on this thread or on a new one) without recursion. Inside the hook, the current frame's
// Pc reads as the instruction about to run, so GetStack(0) is the hooked Lua function and
// GetInfo("l"), GetLocal and SetLocal see its current line and active locals; DebugFrames lists
// the call stack. Values the hook pushes on L and leaves there are dropped when it returns. A
// hook may raise an error (L.RaiseError), which unwinds the script as if the instruction about to
// run had raised it.
func (ls *LState) SetHook(fn HookFunc, mask HookMask) {
	if fn == nil || mask == 0 {
		ls.G.hook = nil
		return
	}
	if h := ls.G.hook; h != nil {
		// replacing the hook from inside it keeps hooks off until it returns
		h.fn, h.mask = fn, mask
		return
	}
	ls.G.hook = &hookState{fn: fn, mask: mask}
}

// Hook returns the installed debug hook and its mask (nil, 0 when none).
func (ls *LState) Hook() (HookFunc, HookMask) {
	if h := ls.G.hook; h != nil {
		return h.fn, h.mask
	}
	return nil, 0
}

func protoLine(p *FunctionProto, pc int) int {
	if pc >= 0 && pc < len(p.DbgSourcePositions) {
		return p.DbgSourcePositions[pc]
	}
	return -1
}

// hookStep runs before the instruction at cf.Pc when a hook is installed. It reports true when
// the hook suspended the thread (mainLoop must return).
func hookStep(L *LState, cf *callFrame) bool {
	h := L.G.hook
	if cf.Fn.IsG {
		return false
	}
	var evs uint8
	if L.hookResume {
		// first instruction after a hook-yield: the position was already tracked
		L.hookResume = false
		evs = L.hookPending
		L.hookPending = 0
	} else {
		if h.running {
			return false
		}
		evs = hookTrack(cf)
	}
	if h.running {
		return false
	}
	if h.mask&MaskCall == 0 {
		evs &^= pendCall
	}
	if h.mask&MaskLine == 0 {
		evs &^= pendLine
	}
	if h.mask&MaskReturn == 0 {
		evs &^= pendReturn
	}
	for evs != 0 {
		var ev HookEvent
		switch {
		case evs&pendCall != 0:
			ev, evs = HookCall, evs&^pendCall
		case evs&pendLine != 0:
			ev, evs = HookLine, evs&^pendLine
		default:
			ev, evs = HookReturn, evs&^pendReturn
		}
		if callHook(L, h, cf, ev) == HookYield && L.CanYield() {
			L.hookPending = evs
			L.hookResume = true
			hookYield(L)
			return true
		}
		if L.G.hook != h {
			return false // removed or replaced by the hook
		}
	}
	return false
}

// hookTrack updates cf's hook bookkeeping for the instruction at cf.Pc and returns the events it
// raises, before masking.
func hookTrack(cf *callFrame) uint8 {
	proto := cf.Fn.Proto
	pc := cf.Pc
	var evs uint8
	switch cf.hookState {
	case frameUnseen:
		if pc == 0 {
			cf.hookState = frameEntered
			evs = pendCall | pendLine
		} else {
			cf.hookState = frameAdopted
			evs = pendLine
		}
	default:
		last := int(cf.hookPc)
		if pc <= last || protoLine(proto, pc) != protoLine(proto, last) {
			evs = pendLine
		}
	}
	cf.hookPc = int32(pc)
	switch int(proto.Code[pc] >> 26) {
	case OP_RETURN:
		if cf.hookState == frameEntered {
			evs |= pendReturn
		}
	case OP_TAILCALL:
		if cf.hookState == frameEntered {
			evs |= pendReturn
		}
		// a Lua callee reuses this frame in place: it must look new to the hook
		cf.hookState = frameUnseen
	}
	return evs
}

func callHook(L *LState, h *hookState, cf *callFrame, ev HookEvent) HookAction {
	pc := cf.Pc
	top := L.reg.Top()
	h.running = true
	// the debug API reads a frame's current instruction at Pc-1 (Pc is past the instruction
	// being run, as in a Go function's caller): show the instruction about to run
	cf.Pc = pc + 1
	defer func() {
		cf.Pc = pc
		h.running = false
		if L.reg.Top() > top {
			L.reg.SetTop(top)
		}
	}()
	return h.fn(L, ev, protoLine(cf.Fn.Proto, pc))
}

// hookYield suspends L, a coroutine that may yield, between two instructions: its frames stay as
// they are and its parent gets a yield of no values.
func hookYield(L *LState) {
	parent := L.Parent
	L.G.CurrentThread = parent
	L.Parent = nil
	if !L.wrapped {
		parent.Push(LTrue)
	}
	L.hookYielded = true
}

// resumeHookYield prepares a hook-suspended thread for its resume.
func (ls *LState) resumeHookYield() {
	ls.hookYielded = false
	if ls.G.hook == nil {
		// nothing will consume the pending events
		ls.hookResume, ls.hookPending = false, 0
	}
}

// DebugFrame describes one frame of the call stack (DebugFrames).
type DebugFrame struct {
	Source      string // chunk name; "[G]" for a Go function
	Line        int    // current line; -1 for a Go function
	LineDefined int    // line the function is defined on; 0 for a main chunk, -1 for Go
	// Name is the global, field or method name the caller called the function by, when the
	// calling instruction tells it (best effort, as in tracebacks); "" otherwise.
	Name  string
	Level int // the level GetStack takes for this frame
	// Go reports a Go function.
	Go bool
}

// DebugFrames returns the call stack of this thread, innermost first. From inside a hook the
// first frame is the hooked Lua function and its Line is the line about to run; from a Go
// function, the first frame is that function.
func (ls *LState) DebugFrames() []DebugFrame {
	var out []DebugFrame
	level := 0
	for fr := ls.currentFrame; fr != nil; fr = fr.Parent {
		df := DebugFrame{Level: level, Name: debugFrameName(fr)}
		if fr.Fn.IsG {
			df.Source, df.Line, df.LineDefined, df.Go = "[G]", -1, -1, true
		} else {
			p := fr.Fn.Proto
			df.Source, df.LineDefined = p.SourceName, p.LineDefined
			pc := fr.Pc - 1
			if pc < 0 {
				pc = 0
			}
			df.Line = protoLine(p, pc)
		}
		out = append(out, df)
		level++
		if !fr.Fn.IsG {
			level += fr.TailCall
		}
	}
	return out
}

func debugFrameName(fr *callFrame) string {
	parent := fr.Parent
	if parent == nil || parent.Fn.IsG || fr.TailCall > 0 {
		return ""
	}
	pc := parent.Pc - 1
	for _, call := range parent.Fn.Proto.DbgCalls {
		if call.Pc == pc {
			if call.Name == "?" {
				return ""
			}
			return call.Name
		}
	}
	return ""
}
