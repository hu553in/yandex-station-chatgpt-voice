package midiled

import (
	"math"
	"time"
)

const (
	ringPerLogo      = RingLEDCount / LogoLEDCount
	maxChannel       = 255.0
	fullTurn         = 2 * math.Pi
	half             = 0.5
	paletteStops     = 6
	frameInterval    = 33 * time.Millisecond
	crossfadeWindow  = 300 * time.Millisecond
	fadeOutDuration  = 400 * time.Millisecond
	maxActiveBlooms  = 6
	goldenAngleStep  = 0.3819660112501051
	connectSlotCount = 4
)

type audioBloom struct {
	active     bool
	center     float64
	width      float64
	age        float64
	lifetime   float64
	intensity  float64
	driftSpeed float64
	colorShift float64
	isMic      bool
}

type activeAnimState struct {
	gradientPhase float64
	playbackBlend float64
	playbackLevel float64
	micBlend      float64
	micLevel      float64
	spawnCooldown float64
	spawnCursor   float64
	blooms        [maxActiveBlooms]audioBloom
}

func paletteStop(index int) (float64, float64, float64) {
	const (
		blueR, blueG, blueB             = 40.0, 85.0, 255.0
		violetR, violetG, violetB       = 143.0, 36.0, 255.0
		magentaR, magentaG, magentaB    = 255.0, 36.0, 136.0
		orangeR, orangeG, orangeB       = 255.0, 123.0, 26.0
		coralR, coralG, coralB          = 255.0, 56.0, 100.0
		indigoR, indigoG, indigoB       = 107.0, 53.0, 255.0
		stopBlue, stopViolet, stopMag   = 0, 1, 2
		stopOrange, stopCoral, stopIndi = 3, 4, 5
	)
	switch index % paletteStops {
	case stopBlue:
		return blueR, blueG, blueB
	case stopViolet:
		return violetR, violetG, violetB
	case stopMag:
		return magentaR, magentaG, magentaB
	case stopOrange:
		return orangeR, orangeG, orangeB
	case stopCoral:
		return coralR, coralG, coralB
	case stopIndi:
		return indigoR, indigoG, indigoB
	default:
		return blueR, blueG, blueB
	}
}

// samplePalette evaluates a seamless closed-loop 360-degree gradient for phase in [0, 1).
func samplePalette(phase float64) (float64, float64, float64) {
	wrapped := phase - math.Floor(phase)
	scaled := wrapped * float64(paletteStops)
	idx := int(math.Floor(scaled)) % paletteStops
	frac := scaled - math.Floor(scaled)
	smooth := half - half*math.Cos(math.Pi*frac)
	r0, g0, b0 := paletteStop(idx)
	r1, g1, b1 := paletteStop(idx + 1)
	return lerp(r0, r1, smooth), lerp(g0, g1, smooth), lerp(b0, b1, smooth)
}

// circularDistance returns the shortest normalized distance on the ring in [0, 0.5].
func circularDistance(a, b float64) float64 {
	d := math.Abs(a - b)
	d -= math.Floor(d)
	if d > half {
		return 1.0 - d
	}
	return d
}

// bloomEnvelope returns a smooth rise-then-gentle-fade curve in [0, 1] for u in [0, 1].
func bloomEnvelope(u, riseFrac float64) float64 {
	if u <= 0 || u >= 1.0 {
		return 0
	}
	if u < riseFrac {
		s := u / riseFrac
		return half - half*math.Cos(math.Pi*s)
	}
	s := (u - riseFrac) / (1.0 - riseFrac)
	fade := half + half*math.Cos(math.Pi*s)
	return fade * fade
}

// connectingFrame renders soft overlapping flashes blooming at varied spots around the ring.
func connectingFrame(elapsed time.Duration) Frame {
	const (
		palettePeriod  = 5.5
		ambientBase    = 0.22
		ambientBreath  = 0.08
		breathPeriod   = 2.6
		flashBaseCycle = 1.25
		flashCycleStep = 0.23
		flashPhaseStep = 0.29
		flashRiseFrac  = 0.34
		flashRadius    = 0.14
		flashBoost     = 0.85
		coreMix        = 0.32
		slotAngleSeed  = 0.17
		coreR          = 255.0
		coreG          = 236.0
		coreB          = 255.0
	)
	var frame Frame
	sec := elapsed.Seconds()
	colorShift := sec / palettePeriod
	ambient := ambientBase + ambientBreath*(half-half*math.Cos(fullTurn*sec/breathPeriod))

	var centers [connectSlotCount]float64
	var strengths [connectSlotCount]float64
	var hues [connectSlotCount]float64
	for slot := range connectSlotCount {
		cycleDur := flashBaseCycle + float64(slot)*flashCycleStep
		phase := sec/cycleDur + float64(slot)*flashPhaseStep
		cycleIdx := math.Floor(phase)
		u := phase - cycleIdx
		centers[slot] = wrapUnit(slotAngleSeed*float64(slot+1) + (cycleIdx+float64(slot))*goldenAngleStep)
		strengths[slot] = bloomEnvelope(u, flashRiseFrac)
		hues[slot] = wrapUnit(centers[slot] - colorShift + float64(slot)*slotAngleSeed)
	}

	for i := range RingLEDCount {
		pos := float64(i) / float64(RingLEDCount)
		r, g, b := samplePalette(pos - colorShift)
		r *= ambient
		g *= ambient
		b *= ambient

		for slot := range connectSlotCount {
			if strengths[slot] <= 0 {
				continue
			}
			dist := circularDistance(pos, centers[slot])
			if dist >= flashRadius {
				continue
			}
			spatial := half + half*math.Cos(math.Pi*dist/flashRadius)
			weight := strengths[slot] * spatial * spatial * flashBoost
			fr, fg, fb := samplePalette(hues[slot])
			mixCore := coreMix * spatial * strengths[slot]
			r += lerp(fr, coreR, mixCore) * weight
			g += lerp(fg, coreG, mixCore) * weight
			b += lerp(fb, coreB, mixCore) * weight
		}

		frame.Ring[i] = RGB{
			R: clampChannel(r),
			G: clampChannel(g),
			B: clampChannel(b),
		}
	}
	frame.Logo = logoFromRing(frame.Ring)
	return frame
}

// activeCallFrame renders a smooth flowing circular gradient with localized audio-reactive flashes.
func activeCallFrame(elapsed time.Duration, state activeAnimState) Frame {
	const (
		breathPeriod  = 3.6
		breathMin     = 0.34
		breathMax     = 0.50
		driftRipple   = 0.06
		rippleLobes   = 2.0
		rippleSpeed   = 0.9
		speechLiftMax = 0.14
		micLiftMax    = 0.08
		bloomRiseFrac = 0.24
		spkCoreMix    = 0.38
		micCoreMix    = 0.25
		spkCoreR      = 255.0
		spkCoreG      = 242.0
		spkCoreB      = 255.0
		micCoreR      = 255.0
		micCoreG      = 212.0
		micCoreB      = 155.0
	)
	var frame Frame
	sec := elapsed.Seconds()
	breath := half - half*math.Cos(fullTurn*sec/breathPeriod)
	baseLevel := lerp(breathMin, breathMax, breath) +
		speechLiftMax*state.playbackBlend*state.playbackLevel +
		micLiftMax*state.micBlend*state.micLevel

	for i := range RingLEDCount {
		pos := float64(i) / float64(RingLEDCount)
		angle := fullTurn * pos
		baseR, baseG, baseB := samplePalette(pos - state.gradientPhase)
		ripple := driftRipple * math.Sin(rippleLobes*angle-rippleSpeed*sec)
		intensity := min(1.0, max(0.0, baseLevel+ripple))

		r := baseR * intensity
		g := baseG * intensity
		b := baseB * intensity

		for _, bl := range state.blooms {
			if !bl.active || bl.lifetime <= 0 {
				continue
			}
			env := bloomEnvelope(bl.age/bl.lifetime, bloomRiseFrac)
			if env <= 0 {
				continue
			}
			dist := circularDistance(pos, bl.center)
			if dist >= bl.width {
				continue
			}
			spatial := half + half*math.Cos(math.Pi*dist/bl.width)
			weight := env * spatial * spatial * bl.intensity
			br, bg, bb := samplePalette(pos - state.gradientPhase + bl.colorShift)
			if bl.isMic {
				core := micCoreMix * spatial * env
				r += lerp(br, micCoreR, core) * weight
				g += lerp(bg, micCoreG, core) * weight
				b += lerp(bb, micCoreB, core) * weight
			} else {
				core := spkCoreMix * spatial * env
				r += lerp(br, spkCoreR, core) * weight
				g += lerp(bg, spkCoreG, core) * weight
				b += lerp(bb, spkCoreB, core) * weight
			}
		}

		frame.Ring[i] = RGB{
			R: clampChannel(r),
			G: clampChannel(g),
			B: clampChannel(b),
		}
	}
	frame.Logo = logoFromRing(frame.Ring)
	return frame
}

func errorFrame(elapsed time.Duration) Frame {
	const (
		pulse1End    = 150 * time.Millisecond
		gapEnd       = 210 * time.Millisecond
		pulse2End    = 370 * time.Millisecond
		fadeEnd      = 520 * time.Millisecond
		gapLevel     = 0.15
		shimmerSpeed = 14.0
		shimmerDepth = 0.25
		shimmerLobes = 2.0
		crimsonR     = 255.0
		crimsonG     = 26.0
		crimsonB     = 10.0
		emberR       = 255.0
		emberG       = 92.0
		emberB       = 0.0
	)
	intensity := 0.0
	switch {
	case elapsed < pulse1End:
		intensity = 1.0
	case elapsed < gapEnd:
		intensity = gapLevel
	case elapsed < pulse2End:
		intensity = 1.0
	case elapsed < fadeEnd:
		intensity = 1.0 - float64(elapsed-pulse2End)/float64(fadeEnd-pulse2End)
	}
	var frame Frame
	if intensity <= 0 {
		return frame
	}
	sec := elapsed.Seconds()
	for i := range RingLEDCount {
		angle := fullTurn * float64(i) / float64(RingLEDCount)
		shimmer := half + half*math.Sin(shimmerLobes*angle-shimmerSpeed*sec)
		level := intensity * (1.0 - shimmerDepth + shimmerDepth*shimmer)
		frame.Ring[i] = RGB{
			R: clampChannel(lerp(crimsonR, emberR, shimmer) * level),
			G: clampChannel(lerp(crimsonG, emberG, shimmer) * level),
			B: clampChannel(lerp(crimsonB, emberB, shimmer) * level),
		}
	}
	frame.Logo = logoFromRing(frame.Ring)
	return frame
}

func blendFrames(from, to Frame, t float64) Frame {
	if t <= 0 {
		return from
	}
	if t >= 1.0 {
		return to
	}
	smooth := half - half*math.Cos(math.Pi*t)
	var out Frame
	for i := range RingLEDCount {
		out.Ring[i] = blendRGB(from.Ring[i], to.Ring[i], smooth)
	}
	for i := range LogoLEDCount {
		out.Logo[i] = blendRGB(from.Logo[i], to.Logo[i], smooth)
	}
	return out
}

func scaleFrame(from Frame, factor float64) Frame {
	if factor <= 0 {
		return Frame{}
	}
	if factor >= 1.0 {
		return from
	}
	var out Frame
	for i := range RingLEDCount {
		out.Ring[i] = scaleRGB(from.Ring[i], factor)
	}
	for i := range LogoLEDCount {
		out.Logo[i] = scaleRGB(from.Logo[i], factor)
	}
	return out
}

func blendRGB(a, b RGB, t float64) RGB {
	return RGB{
		R: clampChannel(lerp(float64(a.R), float64(b.R), t)),
		G: clampChannel(lerp(float64(a.G), float64(b.G), t)),
		B: clampChannel(lerp(float64(a.B), float64(b.B), t)),
	}
}

func scaleRGB(a RGB, factor float64) RGB {
	return RGB{
		R: clampChannel(float64(a.R) * factor),
		G: clampChannel(float64(a.G) * factor),
		B: clampChannel(float64(a.B) * factor),
	}
}

func logoFromRing(ring [RingLEDCount]RGB) [LogoLEDCount]RGB {
	var logo [LogoLEDCount]RGB
	for i := range LogoLEDCount {
		var sumR, sumG, sumB int
		base := i * ringPerLogo
		for offset := range ringPerLogo {
			pixel := ring[base+offset]
			sumR += int(pixel.R)
			sumG += int(pixel.G)
			sumB += int(pixel.B)
		}
		logo[i] = RGB{
			R: clampChannel(float64(sumR) / float64(ringPerLogo)),
			G: clampChannel(float64(sumG) / float64(ringPerLogo)),
			B: clampChannel(float64(sumB) / float64(ringPerLogo)),
		}
	}
	return logo
}

func wrapUnit(v float64) float64 {
	return v - math.Floor(v)
}

func lerp(a, b, t float64) float64 {
	return a + (b-a)*t
}

func clampChannel(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= maxChannel {
		return math.MaxUint8
	}
	return uint8(math.Round(v))
}
