package telegram

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/Jaaayden/telegram-uploader/internal/diagnostics"
)

const (
	autoProbeWindow     = 2 * time.Second
	autoSteadyProbeWait = 45 * time.Second
	autoDegradeWait     = 30 * time.Second
	autoBackoffCooldown = 25 * time.Second
	autoBackoffDedup    = 2 * time.Second
	autoGainThreshold   = 1.08
	autoMaxSaneRTT      = 10 * time.Second
	autoFallbackRTT     = 300 * time.Millisecond
	autoMinCapRTT       = 200 * time.Millisecond
)

type autoState uint8

const (
	autoStateProbing autoState = iota
	autoStateSteady
)

// partBufferPool reuses 512 KiB upload buffers across concurrent workers.
// Workers acquire a slot before borrowing a buffer so peak memory stays
// bounded by effective concurrency × part size.
var partBufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, uploadPartSize)
		return &buf
	},
}

func borrowPartBuffer(partSize int) ([]byte, func()) {
	if partSize != uploadPartSize {
		return make([]byte, partSize), func() {}
	}
	ptr := partBufferPool.Get().(*[]byte)
	buf := *ptr
	return buf, func() {
		partBufferPool.Put(ptr)
	}
}

type concurrencyController struct {
	mu           sync.Mutex
	mode         int
	target       int
	inFlight     int
	waiters      []chan struct{}
	limiter      *RateLimiter
	onChange     func(int)
	lastNotified int
	now          func() time.Time

	state            autoState
	winStart         time.Time
	winBytes         int64
	winParts         int
	winRTTSum        time.Duration
	winMaxInFlight   int
	baseRTT          time.Duration
	prevTarget       int
	prevThroughput   float64
	steadyThroughput float64
	degradeStreak    int
	nextProbeAt      time.Time
	cooldownUntil    time.Time
	lastBackoffAt    time.Time
}

func newConcurrencyController(mode int, limiter *RateLimiter, onChange func(int)) *concurrencyController {
	normalized := normalizeUploadConcurrency(mode)
	cc := &concurrencyController{
		mode:    normalized,
		target:  DefaultAutoConcurrencyInitial,
		limiter: limiter,
		onChange: func(v int) {
			if onChange != nil {
				onChange(v)
			}
		},
		now:   time.Now,
		state: autoStateProbing,
	}
	cc.lastNotified = cc.effectiveLimitLocked()
	return cc
}

func clampAutoConcurrency(v int) int {
	if v < AutoConcurrencyMin {
		return AutoConcurrencyMin
	}
	if v > AutoConcurrencyMax {
		return AutoConcurrencyMax
	}
	return v
}

func (c *concurrencyController) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *concurrencyController) Mode() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mode
}

func (c *concurrencyController) SetMode(mode int) int {
	normalized := normalizeUploadConcurrency(mode)
	c.mu.Lock()
	c.mode = normalized
	if normalized == UploadConcurrencyAuto {
		if c.target == 0 {
			c.target = DefaultAutoConcurrencyInitial
		} else {
			c.target = clampAutoConcurrency(c.target)
		}
		c.resetWindowLocked(c.currentTime())
	}
	effective := c.effectiveLimitLocked()
	c.wakeLocked()
	notify, cb := c.takeNotifyLocked(effective)
	c.mu.Unlock()
	if notify {
		cb(effective)
	}
	return normalized
}

func (c *concurrencyController) Effective() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.effectiveLimitLocked()
}

func (c *concurrencyController) MaxWorkers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mode != UploadConcurrencyAuto {
		return c.mode
	}
	return AutoConcurrencyMax
}

func (c *concurrencyController) effectiveLimitLocked() int {
	if c.mode != UploadConcurrencyAuto {
		return c.mode
	}
	limit := clampAutoConcurrency(c.target)
	if capLimit := c.rateCapLocked(); capLimit < limit {
		limit = capLimit
	}
	return limit
}

func (c *concurrencyController) rateCapLocked() int {
	if c.limiter == nil {
		return AutoConcurrencyMax
	}
	rate := c.limiter.Limit()
	if rate <= 0 {
		return AutoConcurrencyMax
	}
	rtt := c.baseRTT
	if rtt <= 0 {
		rtt = autoFallbackRTT
	}
	if rtt < autoMinCapRTT {
		rtt = autoMinCapRTT
	}
	bdpParts := int(math.Ceil(float64(rate)*rtt.Seconds()/float64(uploadPartSize))) + 1
	return clampAutoConcurrency(bdpParts)
}

func (c *concurrencyController) Acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.inFlight < c.effectiveLimitLocked() && len(c.waiters) == 0 {
		c.inFlight++
		if c.inFlight > c.winMaxInFlight {
			c.winMaxInFlight = c.inFlight
		}
		c.mu.Unlock()
		return c.makeRelease(), nil
	}
	ch := make(chan struct{}, 1)
	c.waiters = append(c.waiters, ch)
	c.mu.Unlock()

	select {
	case <-ch:
		return c.makeRelease(), nil
	case <-ctx.Done():
		c.mu.Lock()
		removed := false
		for i, w := range c.waiters {
			if w == ch {
				c.waiters = append(c.waiters[:i], c.waiters[i+1:]...)
				removed = true
				break
			}
		}
		if !removed {
			// A slot was already handed off to ch concurrently; pass it on.
			select {
			case <-ch:
				c.releaseLocked()
			default:
			}
		}
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *concurrencyController) makeRelease() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			c.releaseLocked()
			c.mu.Unlock()
		})
	}
}

func (c *concurrencyController) releaseLocked() {
	if c.inFlight > 0 {
		c.inFlight--
	}
	c.wakeLocked()
}

func (c *concurrencyController) wakeLocked() {
	limit := c.effectiveLimitLocked()
	for c.inFlight < limit && len(c.waiters) > 0 {
		ch := c.waiters[0]
		c.waiters[0] = nil
		c.waiters = c.waiters[1:]
		c.inFlight++
		if c.inFlight > c.winMaxInFlight {
			c.winMaxInFlight = c.inFlight
		}
		ch <- struct{}{}
	}
}

func (c *concurrencyController) resetWindowLocked(now time.Time) {
	c.winStart = now
	c.winBytes = 0
	c.winParts = 0
	c.winRTTSum = 0
	c.winMaxInFlight = c.inFlight
}

func (c *concurrencyController) takeNotifyLocked(effective int) (bool, func(int)) {
	if effective == c.lastNotified || c.onChange == nil {
		return false, nil
	}
	c.lastNotified = effective
	return true, c.onChange
}

func (c *concurrencyController) RecordPart(bytes int, rtt time.Duration) {
	if bytes <= 0 || rtt <= 0 {
		return
	}
	c.mu.Lock()
	if c.mode != UploadConcurrencyAuto {
		c.mu.Unlock()
		return
	}
	now := c.currentTime()
	if rtt < autoMaxSaneRTT {
		if c.baseRTT == 0 || rtt < c.baseRTT {
			c.baseRTT = rtt
		} else {
			c.baseRTT += (rtt - c.baseRTT) / 64
		}
	}
	if c.winStart.IsZero() {
		c.winStart = now
	}
	c.winBytes += int64(bytes)
	c.winParts++
	if rtt < autoMaxSaneRTT {
		c.winRTTSum += rtt
	} else {
		c.winRTTSum += autoMaxSaneRTT
	}
	if c.inFlight > c.winMaxInFlight {
		c.winMaxInFlight = c.inFlight
	}

	effective := c.effectiveLimitLocked()
	elapsed := now.Sub(c.winStart)
	minParts := max(effective, 4)
	if elapsed < autoProbeWindow || c.winParts < minParts {
		c.mu.Unlock()
		return
	}

	throughput := float64(c.winBytes) / elapsed.Seconds()
	avgRTT := c.winRTTSum / time.Duration(c.winParts)
	saturated := c.winMaxInFlight >= c.target
	c.resetWindowLocked(now)

	if !c.cooldownUntil.IsZero() && now.Before(c.cooldownUntil) {
		c.mu.Unlock()
		return
	}

	oldTarget := c.target
	reason := ""
	switch c.state {
	case autoStateProbing:
		if !saturated {
			break
		}
		if c.prevTarget == 0 {
			c.prevTarget = c.target
			c.prevThroughput = throughput
			if c.target < AutoConcurrencyMax {
				c.target = min(c.target+2, AutoConcurrencyMax)
				reason = "probe_up"
			} else {
				c.steadyThroughput = throughput
				c.nextProbeAt = now.Add(autoSteadyProbeWait)
				c.state = autoStateSteady
			}
			break
		}
		gain := throughput >= c.prevThroughput*autoGainThreshold
		rttOK := c.baseRTT == 0 || avgRTT <= c.baseRTT*16/10
		if gain && rttOK {
			c.prevTarget = c.target
			c.prevThroughput = throughput
			if c.target < AutoConcurrencyMax {
				c.target = min(c.target+2, AutoConcurrencyMax)
				reason = "probe_up"
			} else {
				c.steadyThroughput = throughput
				c.nextProbeAt = now.Add(autoSteadyProbeWait)
				c.state = autoStateSteady
			}
		} else {
			c.target = clampAutoConcurrency(c.prevTarget)
			c.steadyThroughput = c.prevThroughput
			c.prevTarget = 0
			c.degradeStreak = 0
			c.nextProbeAt = now.Add(autoSteadyProbeWait)
			c.state = autoStateSteady
			reason = "knee_lock"
		}
	case autoStateSteady:
		if c.steadyThroughput > 0 && throughput < c.steadyThroughput*0.65 && c.baseRTT > 0 && avgRTT > c.baseRTT*18/10 {
			c.degradeStreak++
			if c.degradeStreak >= 2 && c.target > AutoConcurrencyMin {
				c.target = max(c.target-2, AutoConcurrencyMin)
				c.degradeStreak = 0
				c.steadyThroughput = throughput
				c.nextProbeAt = now.Add(autoDegradeWait)
				reason = "congestion_step_down"
			}
			break
		}
		c.degradeStreak = 0
		if throughput > c.steadyThroughput {
			c.steadyThroughput = throughput
		}
		if !now.Before(c.nextProbeAt) && saturated && c.target < AutoConcurrencyMax {
			c.prevTarget = c.target
			c.prevThroughput = throughput
			c.target = min(c.target+2, AutoConcurrencyMax)
			c.state = autoStateProbing
			reason = "periodic_probe"
		}
	}

	newTarget := c.target
	newEffective := c.effectiveLimitLocked()
	if newTarget != oldTarget {
		c.wakeLocked()
	}
	notify, cb := c.takeNotifyLocked(newEffective)
	c.mu.Unlock()

	if newTarget != oldTarget {
		_ = diagnostics.Logf(
			"upload_concurrency_adapted mode=auto old=%d new=%d effective=%d reason=%s throughput_bps=%.0f avg_rtt_ms=%d",
			oldTarget, newTarget, newEffective, reason, throughput, avgRTT.Milliseconds(),
		)
	}
	if notify {
		cb(newEffective)
	}
}

func (c *concurrencyController) RecordBackoff(reason string) {
	c.mu.Lock()
	if c.mode != UploadConcurrencyAuto {
		c.mu.Unlock()
		return
	}
	now := c.currentTime()
	if !c.lastBackoffAt.IsZero() && now.Sub(c.lastBackoffAt) < autoBackoffDedup {
		c.mu.Unlock()
		return
	}
	c.lastBackoffAt = now
	c.cooldownUntil = now.Add(autoBackoffCooldown)
	c.nextProbeAt = c.cooldownUntil
	c.state = autoStateSteady
	c.prevTarget = 0
	c.prevThroughput = 0
	c.degradeStreak = 0
	c.resetWindowLocked(now)

	oldTarget := c.target
	c.target = max(c.target/2, AutoConcurrencyMin)
	newTarget := c.target
	newEffective := c.effectiveLimitLocked()
	notify, cb := c.takeNotifyLocked(newEffective)
	c.mu.Unlock()

	if newTarget != oldTarget {
		_ = diagnostics.Logf(
			"upload_concurrency_adapted mode=auto old=%d new=%d effective=%d reason=%s",
			oldTarget, newTarget, newEffective, reason,
		)
	}
	if notify {
		cb(newEffective)
	}
}
