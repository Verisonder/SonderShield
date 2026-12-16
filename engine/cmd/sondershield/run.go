package main

import (
	"context"
	"errors"
	"runtime"
	"time"
)

// start turns protection on: the engine serves DNS on the loopback, the computer's DNS is
// pointed at it, the firewall rules go in, and missing lists download. Safe to call twice.
func (a *App) start() error {
	a.mu.Lock()
	if a.on {
		a.mu.Unlock()
		return nil
	}
	a.problem = ""
	a.mu.Unlock()

	a.data.reset()
	a.data.sample(a.plat.rawNetCounters())
	a.hist.reset()
	a.tl.reset()
	a.applyConfig()
	a.eng.SetOutsideInterface(a.plat.outsideInterfaces())
	// First choice: a DNS server on this PC (127.0.0.1:53). When something else already
	// holds port 53 (Windows' connection sharing, Hyper-V, WSL, Docker...), use
	// SonderShield's own network adapter instead, which nothing can block.
	v4, v6, mode := "127.0.0.1", "::1", "local"
	if err := a.eng.StartLocal(dnsPort); err != nil {
		var terr error
		v4, v6, terr = a.plat.startTunDNS(a.eng)
		if terr != nil {
			a.setProblem("Could not start filtering. Port 53 is taken (" + err.Error() + "), and the SonderShield adapter failed: " + terr.Error())
			return terr
		}
		mode = "adapter"
	}
	// No network yet (Wi-Fi still connecting at sign-in) is fine: the background tick
	// points each adapter at us as soon as it connects.
	if err := a.plat.setSystemDNS(v4, v6); err != nil && !errors.Is(err, errNoAdapter) {
		a.eng.Stop()
		a.plat.restoreSystemDNS()
		a.setProblem("Could not point Windows at SonderShield: " + err.Error())
		return err
	}
	a.mu.Lock()
	a.mode = mode
	a.dnsV4, a.dnsV6 = v4, v6
	a.mu.Unlock()

	a.mu.Lock()
	a.on = true
	a.startedAt = time.Now().UnixMilli()
	a.cfg.On = true
	cfg := a.cfg
	a.ctx, a.cancel = context.WithCancel(context.Background())
	a.mu.Unlock()
	a.st.save("config.json", &cfg)

	if cfg.LockDNS {
		a.plat.setDNSLockdown(true, cfg.Upstream)
	}

	a.wg.Add(1)
	go a.background(a.ctx)
	return nil
}

// stop turns protection off and puts the computer's DNS back.
func (a *App) stop() {
	a.mu.Lock()
	if !a.on {
		a.mu.Unlock()
		return
	}
	a.on = false
	a.startedAt = 0
	a.cfg.On = false
	cfg := a.cfg
	cancel := a.cancel
	a.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	a.plat.restoreSystemDNS()
	a.plat.clearFirewall()
	a.plat.setDNSLockdown(false, "")
	a.eng.Stop()
	a.wg.Wait()
	a.st.save("config.json", &cfg)
	a.saveStats()
}

// endSession: Windows is signing out or shutting down. Put the network back as it was, so
// the PC can still get online next time even if SonderShield doesn't start, but keep "on"
// saved so protection comes back when it does.
func (a *App) endSession() {
	a.mu.Lock()
	if !a.on {
		a.mu.Unlock()
		return
	}
	a.on = false
	cancel := a.cancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	a.plat.restoreSystemDNS()
	a.plat.setDNSLockdown(false, "")
	a.eng.Stop()
	a.saveStats()
}

func (a *App) setProblem(msg string) {
	a.mu.Lock()
	a.problem = msg
	a.mu.Unlock()
}

// background downloads missing lists, saves stats, and refreshes lists on a schedule.
func (a *App) background(ctx context.Context) {
	defer a.wg.Done()

	// First, fetch any enabled list we don't have yet, then reload.
	go func() {
		c := a.config()
		on := a.listsNow(c)
		changed := false
		for _, l := range c.allLists() {
			if contains(on, l.ID) && !a.lists.has(l.ID) {
				if ok, _ := a.lists.update(ctx, l, false); ok {
					changed = true
				}
			}
			if ctx.Err() != nil {
				return
			}
		}
		if changed {
			a.applyConfig()
		}
	}()

	save := time.NewTicker(10 * time.Second)
	defer save.Stop()
	update := time.NewTicker(1 * time.Hour)
	defer update.Stop()
	histTick := time.NewTicker(5 * time.Second)
	defer histTick.Stop()
	lastUpdate := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-save.C:
			a.saveStats()
			a.data.sample(a.plat.rawNetCounters())
		case <-histTick.C:
			if runtime.GOOS == "windows" {
				a.mu.Lock()
				v4, v6 := a.dnsV4, a.dnsV6
				a.mu.Unlock()
				a.plat.setSystemDNS(v4, v6) // adapters that connected since (only new ones are touched)
			}
			cs := a.connections()
			a.hist.record(cs)
			a.tl.add(len(cs), a.eng.Blocked())
			a.checkSchedule(ctx)
		case <-update.C:
			c := a.config()
			if c.UpdateHours > 0 && time.Since(lastUpdate) >= time.Duration(c.UpdateHours)*time.Hour {
				lastUpdate = time.Now()
				a.updateAll(ctx, false)
			}
		}
	}
}

func (a *App) saveStats() {
	if cp, ok := a.stats.snapshot(time.Now()); ok {
		a.st.save("stats.json", cp)
	}
}

// updateAll refreshes every enabled list. Returns how many changed.
func (a *App) updateAll(ctx context.Context, force bool) int {
	c := a.config()
	on := a.listsNow(c)
	n := 0
	for _, l := range c.allLists() {
		if !contains(on, l.ID) {
			continue
		}
		if ok, _ := a.lists.update(ctx, l, force); ok {
			n++
		}
		if ctx.Err() != nil {
			break
		}
	}
	if n > 0 && a.running() {
		a.applyConfig()
	}
	return n
}

// active reports whether the computer's DNS is really reaching us: a query seen in the
// last 30 seconds, or protection just started (give it a moment).
func (a *App) active() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.on {
		return false
	}
	// Windows caches answers, so a PC that isn't opening new sites can go quiet for a
	// while with everything fine. Only warn when nothing at all has arrived for a minute
	// after starting, or nothing for five minutes since.
	now := time.Now().UnixMilli()
	if now-a.startedAt < 60_000 {
		return true
	}
	return a.lastQuery >= a.startedAt && now-a.lastQuery < 300_000
}

var errNotRunning = errors.New("not running")

// resumeAfterRestart marks protection as on in the saved settings, after stop() cleared it,
// so a restarted (updated) copy turns it straight back on.
func (a *App) resumeAfterRestart() {
	a.mu.Lock()
	a.cfg.On = true
	cfg := a.cfg
	a.mu.Unlock()
	a.st.save("config.json", &cfg)
}
