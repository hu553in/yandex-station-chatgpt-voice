package voice

import (
	"math"
	"os"
	"strings"
)

func stationMicCompressor() *micCompressor {
	model, err := os.ReadFile("/proc/device-tree/model")
	if err != nil {
		return nil
	}
	return compressorForModel(string(model))
}

func compressorForModel(model string) *micCompressor {
	if strings.TrimRight(model, "\x00\r\n") == "Yandex Cucumber DVT2" {
		return &micCompressor{}
	}
	return nil
}

// One compressor per call. The input is a 20 ms, 16 kHz mono frame.
// Use the already buffered frame for peak detection, without delaying audio.
type micCompressor struct{ gain float64 }

func (c *micCompressor) process(pcm []int16) {
	const (
		exponent      = 0.75
		threshold     = 192.0
		maxGain       = 32.0
		attackSamples = 48           // 3 ms
		releaseFactor = 1.1481536215 // +1.2 dB per 20 ms, about 0.56 s from full scale
	)
	if c == nil || len(pcm) == 0 {
		return
	}
	peak := 0
	for _, s := range pcm {
		peak = max(peak, int(s), -int(s))
	}
	target := maxGain
	if peak > threshold {
		// 4:1 above the threshold. Full-scale input maps to about -3.4 dBFS.
		target *= math.Pow(threshold/float64(peak), exponent)
	}
	if c.gain == 0 {
		c.gain = maxGain
	}
	ramp := len(pcm)
	if target < c.gain {
		ramp = min(attackSamples, ramp)
	} else {
		target = min(target, c.gain*releaseFactor)
	}
	step := (target - c.gain) / float64(ramp)
	ceiling := float64(peak) * target
	for i, s := range pcm {
		if i+1 >= ramp {
			c.gain = target
		} else {
			c.gain += step
			// Fast transients can arrive before the ramp finishes. Lower the
			// gain immediately and hold it down for the rest of the attack.
			if level := math.Abs(float64(s)); level*c.gain > ceiling {
				c.gain = ceiling / level
				step = (target - c.gain) / float64(ramp-i-1)
			}
		}
		pcm[i] = int16(math.Round(float64(s) * c.gain))
	}
}
