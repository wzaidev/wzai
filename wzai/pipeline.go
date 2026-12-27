package wzai

import (
	"time"

	"github.com/wzai/wzai/core"
)

// installPipeline wires the shared dispatch pipeline. Order mirrors mioku:
//
//	correlator dedup -> interactive waiters -> command dispatch -> route handlers
//
// Any stage may consume the event by not calling next.
func (r *Runtime) installPipeline() {
	bus := r.bus
	bus.Use(func(ev *core.Event, next core.Next) {
		// 0. Hold events until startup finished wiring plugins/commands.
		//    Adapters start before plugins, so early events (console input,
		//    a fast first heartbeat) wait here instead of finding no handlers.
		select {
		case <-r.ready:
		case <-r.stopped:
			return
		case <-time.After(30 * time.Second):
			return
		}
		next()
	}, "runtime:ready-gate", true)

	bus.Use(func(ev *core.Event, next core.Next) {
		// 1. Cross-adapter dedup. Only message/notice/request carry identity.
		if r.dedupEnabled() && ev.Kind != core.KindMeta && !ev.DedupBypass {
			if r.correlator.Observe(ev) {
				return // duplicate from another account: drop
			}
		}
		next()
	}, "runtime:dedup", true)

	bus.Use(func(ev *core.Event, next core.Next) {
		// 2. Interactive "wait for next message" flows.
		if ev.Kind == core.KindMessage && r.waiters.Deliver(ev) {
			return
		}
		next()
	}, "runtime:waiters", false)

	bus.Use(func(ev *core.Event, next core.Next) {
		// 3. Commands consume the message before plugin handlers see it.
		if ev.Kind == core.KindMessage && r.commands.Dispatch(ev) {
			return
		}
		next()
	}, "runtime:commands", false)
}

// Commands exposes the command registry.
func (r *Runtime) Commands() *core.CommandManager { return r.commands }

// Permission exposes the role/access resolver.
func (r *Runtime) Permission() *core.Permission { return r.perm }

// AddConfigAdmin 运行期追加管理员（适配器/adapter 注册自身控制台用户）。
func (r *Runtime) AddConfigAdmin(id string) {
	if r == nil || r.perm == nil {
		return
	}
	r.perm.AddAdmin(id)
}

// Waiters exposes the interactive wait registry.
func (r *Runtime) Waiters() *core.WaitManager { return r.waiters }

// Correlator exposes the dedup engine.
func (r *Runtime) Correlator() *core.Correlator { return r.correlator }

// ReloadAccessControl re-reads <cwd>/config/core/access-control.json and
// installs it. Missing file clears the policy.
func (r *Runtime) ReloadAccessControl() error {
	path := accessControlPath(r.cwd)
	a, err := core.LoadAccessControl(path)
	if err != nil {
		return err
	}
	r.perm.SetAccess(a)
	return nil
}
