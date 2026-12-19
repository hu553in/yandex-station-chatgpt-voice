package midiled

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func createFakeCucumberSysfs(t *testing.T, withLogo bool) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows filesystems forbid colons in sysfs LED directory names")
	}
	root := t.TempDir()
	for i := range RingLEDCount {
		for ch := range rgbChannels {
			dir := filepath.Dir(channelPath(root, ch, ringGroup, i, attrTrigger))
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, attrTrigger), []byte(ringTriggerName), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, attrBrightness), []byte("0\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := range ringSyncCount {
		dir := filepath.Join(root, ringSyncName(i))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, attrBrightness), []byte("0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !withLogo {
		return root
	}
	for i := range LogoLEDCount {
		for ch := range rgbChannels {
			dir := filepath.Dir(channelPath(root, ch, logoGroup, i, attrTrigger))
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, attrTrigger), []byte(logoTriggerName), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, attrBrightness), []byte("0\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	logoSyncDir := filepath.Join(root, logoSyncName)
	if err := os.MkdirAll(logoSyncDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logoSyncDir, attrBrightness), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func readFirstLine(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := strings.Cut(string(data), "\n")
	return strings.TrimSpace(line)
}

func TestNewForModel(t *testing.T) {
	sysfs := createFakeCucumberSysfs(t, true)
	for _, model := range []string{"", "unrecognized", "Yandex Cucumber DVT20"} {
		if c := NewForModel(model, sysfs); c != nil {
			c.Close()
			t.Fatalf("model %q unexpectedly enabled LEDs", model)
		}
	}
	if c := NewForModel("Yandex Cucumber DVT2\x00", t.TempDir()); c != nil {
		c.Close()
		t.Fatal("missing sysfs unexpectedly enabled LEDs")
	}
	c := NewForModel("Yandex Cucumber DVT2\x00", sysfs)
	if c == nil {
		t.Fatal("Station Midi with valid sysfs did not enable LEDs")
	}
	c.Close()
}

func TestSysfsDeviceSyncTransactionsAndRelease(t *testing.T) {
	root := createFakeCucumberSysfs(t, true)
	// Simulate stale sync=1 left before Acquire to ensure Acquire resets it cleanly.
	for i := range ringSyncCount {
		syncPath := filepath.Join(root, ringSyncName(i), attrBrightness)
		if err := os.WriteFile(syncPath, []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, logoSyncName, attrBrightness), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dev := newSysfsDevice(root)
	if dev == nil || !dev.hasLogo {
		t.Fatal("expected Cucumber sysfs device with ring and logo")
	}
	if err := dev.Acquire(); err != nil {
		t.Fatal(err)
	}
	for i := range ringSyncCount {
		if got := readFirstLine(t, filepath.Join(root, ringSyncName(i), attrBrightness)); got != "0" {
			t.Fatalf("ring sync %d after acquire = %q, want 0", i, got)
		}
	}
	if got := readFirstLine(t, filepath.Join(root, logoSyncName, attrBrightness)); got != "0" {
		t.Fatalf("logo sync after acquire = %q, want 0", got)
	}
	for i := range RingLEDCount {
		for ch := range rgbChannels {
			got := readFirstLine(t, channelPath(root, ch, ringGroup, i, attrTrigger))
			if got != manualTrigger {
				t.Fatalf("ring %d ch %d trigger = %q, want %q", i, ch, got, manualTrigger)
			}
		}
	}

	var frame Frame
	frame.Ring[0] = RGB{R: 40, G: 85, B: 255}
	frame.Ring[23] = RGB{R: 255, G: 123, B: 26}
	frame.Logo[0] = RGB{R: 143, G: 36, B: 255}
	if err := dev.Render(frame); err != nil {
		t.Fatal(err)
	}
	if got := readFirstLine(t, channelPath(root, 2, ringGroup, 0, attrBrightness)); got != "255" {
		t.Fatalf("ring0 blue = %q, want 255", got)
	}
	if got := readFirstLine(t, channelPath(root, 0, ringGroup, 23, attrBrightness)); got != "255" {
		t.Fatalf("ring23 red = %q, want 255", got)
	}
	if got := readFirstLine(t, channelPath(root, 0, logoGroup, 0, attrBrightness)); got != "143" {
		t.Fatalf("logo0 red = %q, want 143", got)
	}
	// After every committed transaction (1 -> channels -> 0), sync must end at 0 so the hardware latched.
	for i := range ringSyncCount {
		if got := readFirstLine(t, filepath.Join(root, ringSyncName(i), attrBrightness)); got != "0" {
			t.Fatalf("ring sync %d after render = %q, want 0 (committed)", i, got)
		}
	}
	if got := readFirstLine(t, filepath.Join(root, logoSyncName, attrBrightness)); got != "0" {
		t.Fatalf("logo sync after render = %q, want 0 (committed)", got)
	}

	// Render a second different frame and confirm channels update and sync still ends at 0.
	frame.Ring[0] = RGB{R: 255, G: 36, B: 136}
	if err := dev.Render(frame); err != nil {
		t.Fatal(err)
	}
	if got := readFirstLine(t, channelPath(root, 0, ringGroup, 0, attrBrightness)); got != "255" {
		t.Fatalf("ring0 red on frame 2 = %q, want 255", got)
	}
	if got := readFirstLine(t, filepath.Join(root, ringSyncName(0), attrBrightness)); got != "0" {
		t.Fatalf("ring sync 0 after frame 2 = %q, want 0", got)
	}

	// Release must zero every channel, commit sync=0, and restore ledfb triggers.
	dev.Release()
	for i := range RingLEDCount {
		for ch := range rgbChannels {
			brightnessPath := channelPath(root, ch, ringGroup, i, attrBrightness)
			if got := readFirstLine(t, brightnessPath); got != "0" {
				t.Fatalf("ring %d ch %d brightness after release = %q, want 0", i, ch, got)
			}
			triggerPath := channelPath(root, ch, ringGroup, i, attrTrigger)
			if got := readFirstLine(t, triggerPath); got != ringTriggerName {
				t.Fatalf("ring %d ch %d trigger after release = %q, want %q", i, ch, got, ringTriggerName)
			}
		}
	}
	for i := range LogoLEDCount {
		for ch := range rgbChannels {
			brightnessPath := channelPath(root, ch, logoGroup, i, attrBrightness)
			if got := readFirstLine(t, brightnessPath); got != "0" {
				t.Fatalf("logo %d ch %d brightness after release = %q, want 0", i, ch, got)
			}
			triggerPath := channelPath(root, ch, logoGroup, i, attrTrigger)
			if got := readFirstLine(t, triggerPath); got != logoTriggerName {
				t.Fatalf("logo %d ch %d trigger after release = %q, want %q", i, ch, got, logoTriggerName)
			}
		}
	}
	for i := range ringSyncCount {
		if got := readFirstLine(t, filepath.Join(root, ringSyncName(i), attrBrightness)); got != "0" {
			t.Fatalf("ring sync %d after release = %q, want 0", i, got)
		}
	}
	if got := readFirstLine(t, filepath.Join(root, logoSyncName, attrBrightness)); got != "0" {
		t.Fatalf("logo sync after release = %q, want 0", got)
	}
}

func TestSysfsDevicePartialAcquireRestoresTriggers(t *testing.T) {
	root := createFakeCucumberSysfs(t, true)
	if err := os.Remove(channelPath(root, 2, ringGroup, RingLEDCount-1, attrBrightness)); err != nil {
		t.Fatal(err)
	}
	dev := newSysfsDevice(root)
	if dev == nil {
		t.Fatal("expected probe on ring0 to succeed")
	}
	if err := dev.Acquire(); err == nil {
		t.Fatal("partial sysfs unexpectedly acquired")
	}
	if got := readFirstLine(t, channelPath(root, 0, ringGroup, 0, attrTrigger)); got != ringTriggerName {
		t.Fatalf("ring0 trigger after failed acquire = %q, want %q", got, ringTriggerName)
	}
}

func rgbDistance(a, b RGB) float64 {
	dr := float64(int(a.R) - int(b.R))
	dg := float64(int(a.G) - int(b.G))
	db := float64(int(a.B) - int(b.B))
	return math.Sqrt(dr*dr + dg*dg + db*db)
}

func frameMaxChannel(frame Frame) uint8 {
	var peak uint8
	for _, p := range frame.Ring {
		peak = max(peak, p.R, p.G, p.B)
	}
	return peak
}

func frameSum(frame Frame) int {
	total := 0
	for _, p := range frame.Ring {
		total += int(p.R) + int(p.G) + int(p.B)
	}
	return total
}

func TestCircularGradientWrapAroundContinuity(t *testing.T) {
	frames := []Frame{
		connectingFrame(450 * time.Millisecond),
		activeCallFrame(500*time.Millisecond, activeAnimState{gradientPhase: 0.37}),
		activeCallFrame(750*time.Millisecond, activeAnimState{
			gradientPhase: 0.81,
			playbackBlend: 1.0,
			playbackLevel: 0.9,
			blooms: [maxActiveBlooms]audioBloom{
				{active: true, center: 0.98, width: spkBloomWidth, age: 0.2, lifetime: 0.8, intensity: 0.85},
			},
		}),
	}
	for idx, frame := range frames {
		maxAdj := 0.0
		for i := range RingLEDCount - 1 {
			maxAdj = max(maxAdj, rgbDistance(frame.Ring[i], frame.Ring[i+1]))
		}
		seam := rgbDistance(frame.Ring[RingLEDCount-1], frame.Ring[0])
		if seam > maxAdj*1.25+3.0 {
			t.Fatalf("frame %d has visible circular seam: seam=%.1f maxAdj=%.1f", idx, seam, maxAdj)
		}
	}
}

func TestDistinctBrightAnimationsAndAudioReactivity(t *testing.T) {
	conn0 := connectingFrame(350 * time.Millisecond)
	conn1 := connectingFrame(950 * time.Millisecond)
	if conn0 == conn1 {
		t.Fatal("connecting animation must evolve over time")
	}
	if peak := frameMaxChannel(conn0); peak < 180 {
		t.Fatalf("connecting flash too dim: peak=%d, want >= 180", peak)
	}
	if conn0.Logo == ([LogoLEDCount]RGB{}) {
		t.Fatal("connecting animation must drive logo LEDs")
	}

	err1 := errorFrame(50 * time.Millisecond)
	errGap := errorFrame(180 * time.Millisecond)
	err2 := errorFrame(260 * time.Millisecond)
	errEnd := errorFrame(600 * time.Millisecond)
	if frameMaxChannel(err1) < 200 {
		t.Fatalf("error pulse too dim: peak=%d", frameMaxChannel(err1))
	}
	if err1.Ring[0].R <= errGap.Ring[0].R || err2.Ring[0].R <= errGap.Ring[0].R {
		t.Fatalf("error animation must double-pulse: p1=%+v gap=%+v p2=%+v", err1.Ring[0], errGap.Ring[0], err2.Ring[0])
	}
	if frameSum(errEnd) != 0 {
		t.Fatal("error animation must fade out after completion")
	}

	now := time.Unix(1_700_000_000, 0)
	c := &Controller{
		tickInterval: time.Hour,
		now:          func() time.Time { return now },
		wake:         make(chan struct{}, 1),
		stop:         make(chan struct{}),
	}
	c.mode = ModeActive
	c.modeStarted = now
	c.lastTickAt = now
	silent0 := c.nextFrameLocked(now)
	now = now.Add(250 * time.Millisecond)
	silent1 := c.nextFrameLocked(now)
	if silent0 == silent1 {
		t.Fatal("active listening animation must continuously flow even during silence")
	}

	// Mic input reactivity spawns warm localized blooms.
	var micFrame Frame
	for range 8 {
		c.ObserveMicPeak(12000)
		now = now.Add(frameInterval)
		micFrame = c.nextFrameLocked(now)
	}
	if frameSum(micFrame) <= frameSum(silent0) {
		t.Fatalf("user speech should brighten active ring: silent=%d mic=%d", frameSum(silent0), frameSum(micFrame))
	}

	// ChatGPT playback spawns multiple localized blooms across distinct spots on the ring.
	var spkFrame Frame
	for range 12 {
		c.ObservePlaybackPeak(11000)
		now = now.Add(frameInterval)
		spkFrame = c.nextFrameLocked(now)
	}
	activeBlooms := 0
	for _, b := range c.anim.blooms {
		if b.active {
			activeBlooms++
		}
	}
	if activeBlooms < 2 {
		t.Fatalf("expected multiple localized audio blooms during speech, got %d", activeBlooms)
	}
	if peak := frameMaxChannel(spkFrame); peak < 200 {
		t.Fatalf("speaking frame peak too dim: %d, want >= 200", peak)
	}
	if frameSum(spkFrame) <= frameSum(silent0) {
		t.Fatalf("playback speech should brighten active ring: silent=%d spk=%d", frameSum(silent0), frameSum(spkFrame))
	}

	// Silence decays audio blends and clears finished blooms.
	now = now.Add(playbackHold + time.Second)
	for range 45 {
		now = now.Add(frameInterval)
		c.nextFrameLocked(now)
	}
	if c.anim.playbackBlend > 0.1 || c.anim.micBlend > 0.1 {
		t.Fatalf("audio blends did not decay after silence: playback=%f mic=%f", c.anim.playbackBlend, c.anim.micBlend)
	}
}

func TestConnectingToActiveCrossfadeAndSmoothFadeOut(t *testing.T) {
	backend := &fakeBackend{rendered: make(chan Frame, 32)}
	now := time.Unix(1_700_000_000, 0)
	c := &Controller{
		backend:      backend,
		tickInterval: time.Hour,
		now:          func() time.Time { return now },
		wake:         make(chan struct{}, 1),
		stop:         make(chan struct{}),
	}

	// Render connecting frame.
	c.mode = ModeConnecting
	c.modeStarted = now
	if !c.step() {
		t.Fatal("connecting step returned false")
	}
	connFrame := <-backend.rendered

	// Transition to active: crossfade window (300ms) must be active.
	now = now.Add(50 * time.Millisecond)
	c.mu.Lock()
	c.blendFrom = c.lastRendered
	c.blendUntil = now.Add(crossfadeWindow)
	c.mode = ModeActive
	c.modeStarted = now
	c.lastTickAt = now
	c.mu.Unlock()

	now = now.Add(150 * time.Millisecond)
	if !c.step() {
		t.Fatal("crossfade step returned false")
	}
	midFrame := <-backend.rendered
	if midFrame == connFrame {
		t.Fatal("crossfade frame did not blend away from connecting frame")
	}

	// Enter ModeFadeOut: brightness must monotonically decay and release after 400ms.
	now = now.Add(200 * time.Millisecond)
	if !c.step() {
		t.Fatal("post-crossfade active step returned false")
	}
	activeStart := <-backend.rendered
	if frameSum(activeStart) == 0 {
		t.Fatal("expected non-zero active frame before fade-out")
	}

	c.SetMode(ModeFadeOut)
	now = now.Add(120 * time.Millisecond)
	if !c.step() {
		t.Fatal("fade-out should still be running at 120ms")
	}
	fadeEarly := <-backend.rendered

	now = now.Add(160 * time.Millisecond)
	if !c.step() {
		t.Fatal("fade-out should still be running at 280ms")
	}
	fadeLate := <-backend.rendered

	if frameSum(fadeEarly) >= frameSum(activeStart) || frameSum(fadeLate) >= frameSum(fadeEarly) {
		t.Fatalf(
			"fade-out did not decay monotonically: start=%d early=%d late=%d",
			frameSum(activeStart),
			frameSum(fadeEarly),
			frameSum(fadeLate),
		)
	}

	now = now.Add(200 * time.Millisecond)
	if c.step() {
		t.Fatal("fade-out should complete and stop ticking after 400ms")
	}
	backend.mu.Lock()
	acquired, releases := backend.acquired, backend.releases
	backend.mu.Unlock()
	if acquired || releases == 0 {
		t.Fatalf("completed fade-out did not release backend: acquired=%v releases=%d", acquired, releases)
	}
}

type fakeBackend struct {
	mu       sync.Mutex
	acquired bool
	acquires int
	releases int
	rendered chan Frame
}

func (b *fakeBackend) Acquire() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.acquired = true
	b.acquires++
	return nil
}

func (b *fakeBackend) Render(frame Frame) error {
	select {
	case b.rendered <- frame:
	default:
	}
	return nil
}

func (b *fakeBackend) Release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.acquired = false
	b.releases++
}

func TestControllerSynchronousReleaseOnIdle(t *testing.T) {
	backend := &fakeBackend{rendered: make(chan Frame, 16)}
	c := NewController(backend, 5*time.Millisecond)
	defer c.Close()

	c.SetMode(ModeConnecting)
	select {
	case <-backend.rendered:
	case <-time.After(time.Second):
		t.Fatal("controller never rendered connecting frame")
	}

	c.SetMode(ModeIdle)
	backend.mu.Lock()
	acquired, releases := backend.acquired, backend.releases
	backend.mu.Unlock()
	if acquired || releases == 0 {
		t.Fatalf("SetMode(ModeIdle) did not synchronously release backend: acquired=%v releases=%d", acquired, releases)
	}
}
