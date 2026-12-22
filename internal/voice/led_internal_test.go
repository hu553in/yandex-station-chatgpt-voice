package voice

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

type fakeLEDIndicator struct {
	mu           sync.Mutex
	mode         ledMode
	transitions  []ledMode
	playbackPeak int
	micPeak      int
	closed       bool
	changed      chan ledMode
}

func newFakeLEDIndicator() *fakeLEDIndicator {
	return &fakeLEDIndicator{changed: make(chan ledMode, 32)}
}

func (f *fakeLEDIndicator) setMode(mode ledMode) {
	f.mu.Lock()
	f.mode = mode
	f.transitions = append(f.transitions, mode)
	f.mu.Unlock()
	select {
	case f.changed <- mode:
	default:
	}
}

func (f *fakeLEDIndicator) observePlaybackPeak(peak int) {
	f.mu.Lock()
	f.playbackPeak = max(f.playbackPeak, peak)
	f.mu.Unlock()
}

func (f *fakeLEDIndicator) observeMicPeak(peak int) {
	f.mu.Lock()
	f.micPeak = max(f.micPeak, peak)
	f.mu.Unlock()
}

func (f *fakeLEDIndicator) close() {
	f.mu.Lock()
	f.closed = true
	f.mode = ledIdle
	f.mu.Unlock()
}

func (f *fakeLEDIndicator) currentMode() ledMode {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mode
}

func TestAlicePriorityReleasesLEDImmediately(t *testing.T) {
	led := newFakeLEDIndicator()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	client, server := net.Pipe()
	entered := make(chan *stationEpoch, 1)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		_ = serveStationWithLED(ctx, client, io.Discard, led, func(e *stationEpoch, _ *stationGate) error {
			e.setLED(ledConnecting)
			entered <- e
			<-e.ctx.Done()
			return context.Cause(e.ctx)
		}, func(context.Context, cueFrequency) error { return nil })
	}()
	t.Cleanup(func() { cancel(); _ = server.Close(); <-returned })

	if _, err := server.Write(framedIPC(3, wireInt(nil, 1, 0))); err != nil {
		t.Fatal(err)
	}
	var epoch *stationEpoch
	select {
	case epoch = <-entered:
	case <-ctx.Done():
		t.Fatal("attempt did not start")
	}
	if got := led.currentMode(); got != ledConnecting {
		t.Fatalf("mode while connecting = %v, want ledConnecting", got)
	}

	// Native Alice leaves IDLE -> LED must immediately switch back to ledIdle.
	if _, err := server.Write(framedIPC(3, wireInt(nil, 1, 1))); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && led.currentMode() != ledIdle {
		time.Sleep(5 * time.Millisecond)
	}
	if got := led.currentMode(); got != ledIdle {
		t.Fatalf("Alice priority did not release LED: mode=%v", got)
	}

	// Revoked epoch cannot turn LEDs back on.
	epoch.setLED(ledActive)
	if got := led.currentMode(); got != ledIdle {
		t.Fatalf("revoked epoch re-enabled LED: mode=%v", got)
	}
}

func TestFailureCueDrivesErrorLEDAndReleases(t *testing.T) {
	led := newFakeLEDIndicator()
	gate := newStationGate()
	gate.observe(nativeEvent{stateChanged: true, state: aliceIdle})
	epoch := gate.begin(t.Context())
	if epoch == nil {
		t.Fatal("expected idle gate to begin epoch")
	}
	epoch.led = led

	sawErrorDuringCue := false
	err := finishStationAttempt(t.Context(), gate, epoch, voiceCallError{errors.New("setup failed")}, func(
		_ context.Context,
		freq cueFrequency,
	) error {
		if freq != failureCueFrequency {
			t.Fatalf("unexpected cue frequency %v", freq)
		}
		sawErrorDuringCue = led.currentMode() == ledError
		return nil
	})
	if err != nil {
		t.Fatalf("finishStationAttempt returned unexpected fatal error: %v", err)
	}
	if !sawErrorDuringCue {
		t.Fatal("failure cue did not activate ledError")
	}
	if got := led.currentMode(); got != ledFadeOut {
		t.Fatalf("failure cue did not transition to ledFadeOut on completion: mode=%v", got)
	}
}

func TestAliceInterruptsMidFadeOut(t *testing.T) {
	led := newFakeLEDIndicator()
	gate := newStationGate()
	gate.led = led
	gate.observe(nativeEvent{stateChanged: true, state: aliceIdle})
	led.setMode(ledFadeOut)

	// Even with no active epoch, Alice leaving IDLE must immediately release LEDs.
	gate.observe(nativeEvent{stateChanged: true, state: aliceListening})
	if got := led.currentMode(); got != ledIdle {
		t.Fatalf("Alice activation during fade-out did not force ledIdle: mode=%v", got)
	}
}

func TestAudioCallbackForwardsPlaybackPeakToLED(t *testing.T) {
	e := newStationEpoch(t.Context(), 1)
	led := newFakeLEDIndicator()
	e.led = led

	pcm := make([]int16, 16)
	pcm[4] = -9500
	pcm[5] = 4200
	e.output.queueDecoded(pcm)

	out := make([]byte, 8*stereoFrameBytes)
	e.output.callback(out, nil, 8)

	led.mu.Lock()
	got := led.playbackPeak
	led.mu.Unlock()
	if got != 9500 {
		t.Fatalf("playbackPeak = %d, want 9500", got)
	}
}
