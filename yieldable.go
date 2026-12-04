package lua

// Helpers for a host that runs its scripts inside coroutines and lets a Go function suspend one
// (WaypointMU's wait()).

// CanYield reports whether a Go function running on ls may yield now (return ls.Yield(...)): ls
// is a coroutine, and no Lua call made from Go lies between the function and the coroutine's
// body. Such a call (pcall, a metamethod, a generic-for iterator, a table.sort comparator,
// string.gsub's replacement function, a host function calling back into Lua) runs in a nested
// loop that a yield cannot leave; Lua 5.1 refuses the same yields ("attempt to yield across
// metamethod/C-call boundary").
func (ls *LState) CanYield() bool {
	return ls.Parent != nil && ls.goCalls == 0
}

// ResetThread makes a coroutine that has finished reusable, so a host can keep a pool of threads
// instead of allocating a registry and call stack per call. It reports false, and changes nothing,
// unless the thread has no call frame left (it returned, or a Go function it tail-called yielded
// as it ended) and no open upvalue: a suspended or running thread, one an error left mid-stack,
// or one whose locals a closure still shares is not reset.
func (ls *LState) ResetThread() bool {
	if ls.Parent != nil || !ls.stack.IsEmpty() || ls.goCalls != 0 || ls.uvcache != nil {
		return false
	}
	ls.reg.SetTop(0)
	ls.currentFrame = nil
	ls.Dead = false
	ls.wrapped = false
	ls.catchBase = 0
	ls.hookYielded, ls.hookResume, ls.hookPending = false, false, 0
	if ls.ctxCancelFn != nil {
		ls.ctxCancelFn()
	}
	ls.ctx, ls.ctxCancelFn = nil, nil
	ls.mainLoop = mainLoop
	return true
}
