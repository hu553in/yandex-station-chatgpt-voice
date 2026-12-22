package midiled

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

const (
	playbackPeakThreshold = 420
	playbackPeakCeiling   = 11000.0
	playbackHold          = 300 * time.Millisecond
	playbackBlendAttack   = 0.18
	playbackBlendRelease  = 0.08
	playbackLevelAttack   = 0.24
	playbackLevelRelease  = 0.10

	micPeakThreshold = 900
	micPeakCeiling   = 14000.0
	micHold          = 260 * time.Millisecond
	micBlendAttack   = 0.16
	micBlendRelease  = 0.09
	micLevelAttack   = 0.22
	micLevelRelease  = 0.12

	baseFlowSpeed     = 0.10
	micFlowBoost      = 0.06
	playbackFlowBoost = 0.12
	maxFrameDeltaSec  = 0.15

	spkCooldownMin = 0.11
	spkCooldownMax = 0.22
	spkLifetimeMin = 0.65
	spkLifetimeMax = 0.92
	spkBloomWidth  = 0.17
	spkBloomMinAmp = 0.45
	spkBloomMaxAmp = 0.95
	spkDriftSpeed  = 0.11

	micCooldownMin = 0.18
	micCooldownMax = 0.30
	micLifetimeMin = 0.72
	micLifetimeMax = 0.98
	micBloomWidth  = 0.20
	micBloomMinAmp = 0.32
	micBloomMaxAmp = 0.68
	micDriftSpeed  = -0.07

	bloomColorSpan     = 0.22
	bloomSpawnLevelMin = 0.15
	fadeEasePower      = 1.5
	parityModulus      = 2
)

// Mode represents the high-level voice call state rendered on the Station Midi LEDs.
type Mode uint8

const (
	// ModeIdle immediately releases the ring and logo back to native firmware control.
	ModeIdle Mode = iota
	// ModeConnecting renders soft localized gradient flashes after wake confirmation.
	ModeConnecting
	// ModeActive renders a flowing gradient with localized audio-reactive flashes.
	ModeActive
	// ModeError renders a crimson double pulse on call setup failure.
	ModeError
	// ModeFadeOut smoothly fades the last rendered frame to off before releasing hardware.
	ModeFadeOut
)

// Controller drives Station Midi LED animations asynchronously while preserving synchronous release.
type Controller struct {
	backend      Backend
	tickInterval time.Duration
	now          func() time.Time

	mu           sync.Mutex
	mode         Mode
	modeStarted  time.Time
	lastTickAt   time.Time
	acquired     bool
	closed       bool
	hasRendered  bool
	lastRendered Frame
	blendFrom    Frame
	blendUntil   time.Time
	fadeFrom     Frame
	anim         activeAnimState
	playbackHold time.Time
	micHold      time.Time

	playbackPeak atomic.Int64
	micPeak      atomic.Int64

	wake      chan struct{}
	stop      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewForStation returns a Controller on Yandex Station Midi boards with Cucumber sysfs LEDs, or nil.
func NewForStation() *Controller {
	return NewForModel(ReadStationModel(), DefaultSysfsRoot)
}

// NewForModel returns a Controller when model matches Station Midi and sysfsRoot exposes Cucumber LEDs.
func NewForModel(model, sysfsRoot string) *Controller {
	if !IsStationMidiModel(model) {
		return nil
	}
	device := newSysfsDevice(sysfsRoot)
	if device == nil {
		return nil
	}
	return NewController(device, frameInterval)
}

// NewController creates a Controller backed by backend with the given animation frame interval.
func NewController(backend Backend, tickInterval time.Duration) *Controller {
	c := &Controller{
		backend:      backend,
		tickInterval: tickInterval,
		now:          time.Now,
		wake:         make(chan struct{}, 1),
		stop:         make(chan struct{}),
	}
	c.wg.Go(c.loop)
	return c
}

// ObservePlaybackPeak records the maximum ChatGPT playback PCM amplitude since the last frame.
func (c *Controller) ObservePlaybackPeak(peak int) {
	if c == nil || peak <= 0 {
		return
	}
	storeMaxAtomic(&c.playbackPeak, int64(min(peak, math.MaxInt16)))
}

// ObserveMicPeak records the maximum user microphone PCM amplitude since the last frame.
func (c *Controller) ObserveMicPeak(peak int) {
	if c == nil || peak <= 0 {
		return
	}
	storeMaxAtomic(&c.micPeak, int64(min(peak, math.MaxInt16)))
}

func storeMaxAtomic(target *atomic.Int64, value int64) {
	for {
		prev := target.Load()
		if value <= prev {
			return
		}
		if target.CompareAndSwap(prev, value) {
			return
		}
	}
}

// SetMode switches the visual state; ModeIdle synchronously turns off and releases the LEDs.
func (c *Controller) SetMode(mode Mode) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if mode == ModeIdle {
		c.releaseLocked()
		c.mu.Unlock()
		return
	}
	if mode == ModeFadeOut {
		if !c.acquired || !c.hasRendered || c.mode == ModeIdle {
			c.releaseLocked()
			c.mu.Unlock()
			return
		}
		if c.mode != ModeFadeOut {
			now := c.now()
			c.mode = ModeFadeOut
			c.modeStarted = now
			c.fadeFrom = c.lastRendered
			c.blendUntil = time.Time{}
		}
		c.mu.Unlock()
		c.signalWake()
		return
	}
	if c.mode != mode {
		now := c.now()
		if c.hasRendered && c.mode != ModeIdle {
			c.blendFrom = c.lastRendered
			c.blendUntil = now.Add(crossfadeWindow)
		} else {
			c.blendUntil = time.Time{}
		}
		c.mode = mode
		c.modeStarted = now
		c.lastTickAt = now
		if mode != ModeActive {
			c.resetActiveStateLocked()
		}
	}
	c.mu.Unlock()
	c.signalWake()
}

func (c *Controller) signalWake() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *Controller) releaseLocked() {
	c.resetActiveStateLocked()
	c.mode = ModeIdle
	c.hasRendered = false
	c.lastRendered = Frame{}
	c.blendUntil = time.Time{}
	c.fadeFrom = Frame{}
	if c.acquired {
		c.backend.Release()
		c.acquired = false
	}
}

func (c *Controller) resetActiveStateLocked() {
	c.anim = activeAnimState{}
	c.playbackHold = time.Time{}
	c.micHold = time.Time{}
	c.lastTickAt = time.Time{}
	c.playbackPeak.Store(0)
	c.micPeak.Store(0)
}

// Close stops the animation loop and synchronously releases hardware ownership.
func (c *Controller) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.releaseLocked()
		c.mu.Unlock()
		close(c.stop)
		c.wg.Wait()
	})
}

func (c *Controller) loop() {
	var ticker *time.Ticker
	var tickCh <-chan time.Time
	stopTicker := func() {
		if ticker != nil {
			ticker.Stop()
			ticker = nil
			tickCh = nil
		}
	}
	defer stopTicker()
	for {
		select {
		case <-c.stop:
			return
		case <-c.wake:
			if c.step() {
				if ticker == nil {
					ticker = time.NewTicker(c.tickInterval)
					tickCh = ticker.C
				}
			} else {
				stopTicker()
			}
		case <-tickCh:
			if !c.step() {
				stopTicker()
			}
		}
	}
}

func (c *Controller) step() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.mode == ModeIdle {
		return false
	}
	now := c.now()
	if c.mode == ModeFadeOut {
		return c.stepFadeOutLocked(now)
	}
	if !c.acquired {
		if err := c.backend.Acquire(); err != nil {
			return false
		}
		c.acquired = true
	}
	frame := c.nextFrameLocked(now)
	if !c.blendUntil.IsZero() && now.Before(c.blendUntil) {
		remaining := c.blendUntil.Sub(now)
		progress := 1.0 - float64(remaining)/float64(crossfadeWindow)
		frame = blendFrames(c.blendFrom, frame, progress)
	} else {
		c.blendUntil = time.Time{}
	}
	if err := c.backend.Render(frame); err != nil {
		c.releaseLocked()
		return false
	}
	c.lastRendered = frame
	c.hasRendered = true
	return true
}

func (c *Controller) stepFadeOutLocked(now time.Time) bool {
	if !c.acquired {
		c.releaseLocked()
		return false
	}
	elapsed := max(0, now.Sub(c.modeStarted))
	if elapsed >= fadeOutDuration {
		c.releaseLocked()
		return false
	}
	progress := float64(elapsed) / float64(fadeOutDuration)
	factor := math.Pow(1.0-progress, fadeEasePower)
	frame := scaleFrame(c.fadeFrom, factor)
	if err := c.backend.Render(frame); err != nil {
		c.releaseLocked()
		return false
	}
	c.lastRendered = frame
	c.hasRendered = true
	return true
}

func (c *Controller) nextFrameLocked(now time.Time) Frame {
	elapsed := max(0, now.Sub(c.modeStarted))
	switch c.mode {
	case ModeIdle, ModeFadeOut:
		return Frame{}
	case ModeConnecting:
		return connectingFrame(elapsed)
	case ModeActive:
		c.advanceActiveLocked(now)
		return activeCallFrame(elapsed, c.anim)
	case ModeError:
		return errorFrame(elapsed)
	}
	return Frame{}
}

type envelopeConfig struct {
	threshold    int64
	ceiling      float64
	hold         time.Duration
	blendAttack  float64
	blendRelease float64
	levelAttack  float64
	levelRelease float64
}

func (c *Controller) advanceActiveLocked(now time.Time) {
	dt := frameInterval.Seconds()
	if !c.lastTickAt.IsZero() {
		dt = min(maxFrameDeltaSec, max(0.0, now.Sub(c.lastTickAt).Seconds()))
	}
	c.lastTickAt = now

	playbackActive, targetPlayback := sampleEnvelope(
		c.playbackPeak.Swap(0),
		now,
		&c.playbackHold,
		&c.anim.playbackBlend,
		&c.anim.playbackLevel,
		envelopeConfig{
			threshold:    playbackPeakThreshold,
			ceiling:      playbackPeakCeiling,
			hold:         playbackHold,
			blendAttack:  playbackBlendAttack,
			blendRelease: playbackBlendRelease,
			levelAttack:  playbackLevelAttack,
			levelRelease: playbackLevelRelease,
		},
	)
	micActive, targetMic := sampleEnvelope(
		c.micPeak.Swap(0),
		now,
		&c.micHold,
		&c.anim.micBlend,
		&c.anim.micLevel,
		envelopeConfig{
			threshold:    micPeakThreshold,
			ceiling:      micPeakCeiling,
			hold:         micHold,
			blendAttack:  micBlendAttack,
			blendRelease: micBlendRelease,
			levelAttack:  micLevelAttack,
			levelRelease: micLevelRelease,
		},
	)

	speed := baseFlowSpeed + micFlowBoost*c.anim.micBlend + playbackFlowBoost*c.anim.playbackBlend
	c.anim.gradientPhase = wrapUnit(c.anim.gradientPhase + dt*speed)

	c.advanceBloomsLocked(dt, playbackActive, targetPlayback, micActive, targetMic)
}

func sampleEnvelope(
	peak int64,
	now time.Time,
	hold *time.Time,
	blend, level *float64,
	cfg envelopeConfig,
) (bool, float64) {
	active := false
	target := 0.0
	if peak >= cfg.threshold {
		active = true
		*hold = now.Add(cfg.hold)
		target = min(1.0, float64(peak)/cfg.ceiling)
	} else if !hold.IsZero() && now.Before(*hold) {
		active = true
	}
	if active {
		*blend += (1.0 - *blend) * cfg.blendAttack
	} else {
		*blend *= 1.0 - cfg.blendRelease
	}
	if target > *level {
		*level += (target - *level) * cfg.levelAttack
	} else {
		*level += (target - *level) * cfg.levelRelease
	}
	return active, target
}

func (c *Controller) advanceBloomsLocked(
	dt float64,
	playbackActive bool,
	playbackTarget float64,
	micActive bool,
	micTarget float64,
) {
	for i := range maxActiveBlooms {
		if !c.anim.blooms[i].active {
			continue
		}
		c.anim.blooms[i].age += dt
		if c.anim.blooms[i].age >= c.anim.blooms[i].lifetime {
			c.anim.blooms[i].active = false
			continue
		}
		c.anim.blooms[i].center = wrapUnit(c.anim.blooms[i].center + dt*c.anim.blooms[i].driftSpeed)
	}

	c.anim.spawnCooldown = max(0.0, c.anim.spawnCooldown-dt)
	if c.anim.spawnCooldown > 0 {
		return
	}
	if playbackActive && (playbackTarget > 0 || c.anim.playbackLevel > bloomSpawnLevelMin) {
		strength := max(playbackTarget, c.anim.playbackLevel)
		c.spawnBloomLocked(strength, false)
		c.anim.spawnCooldown = lerp(spkCooldownMax, spkCooldownMin, strength)
		return
	}
	if micActive && (micTarget > 0 || c.anim.micLevel > bloomSpawnLevelMin) {
		strength := max(micTarget, c.anim.micLevel)
		c.spawnBloomLocked(strength, true)
		c.anim.spawnCooldown = lerp(micCooldownMax, micCooldownMin, strength)
	}
}

func (c *Controller) spawnBloomLocked(strength float64, isMic bool) {
	slot := -1
	oldestAge := -1.0
	for i := range maxActiveBlooms {
		if !c.anim.blooms[i].active {
			slot = i
			break
		}
		if c.anim.blooms[i].age > oldestAge {
			oldestAge = c.anim.blooms[i].age
			slot = i
		}
	}
	if slot < 0 {
		return
	}
	c.anim.spawnCursor = wrapUnit(c.anim.spawnCursor + goldenAngleStep)
	colorOffset := (c.anim.spawnCursor - half) * bloomColorSpan
	if isMic {
		c.anim.blooms[slot] = audioBloom{
			active:     true,
			center:     c.anim.spawnCursor,
			width:      micBloomWidth,
			lifetime:   lerp(micLifetimeMin, micLifetimeMax, strength),
			intensity:  lerp(micBloomMinAmp, micBloomMaxAmp, strength),
			driftSpeed: micDriftSpeed,
			colorShift: colorOffset,
			isMic:      true,
		}
		return
	}
	direction := 1.0
	if slot%parityModulus == 1 {
		direction = -1.0
	}
	c.anim.blooms[slot] = audioBloom{
		active:     true,
		center:     c.anim.spawnCursor,
		width:      spkBloomWidth,
		lifetime:   lerp(spkLifetimeMin, spkLifetimeMax, strength),
		intensity:  lerp(spkBloomMinAmp, spkBloomMaxAmp, strength),
		driftSpeed: spkDriftSpeed * direction,
		colorShift: colorOffset,
	}
}
