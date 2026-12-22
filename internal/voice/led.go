package voice

type ledMode uint8

const (
	ledIdle ledMode = iota
	ledConnecting
	ledActive
	ledError
	ledFadeOut
)

type ledIndicator interface {
	setMode(mode ledMode)
	observePlaybackPeak(peak int)
	observeMicPeak(peak int)
	close()
}

func setIndicatorMode(led ledIndicator, mode ledMode) {
	if led != nil {
		led.setMode(mode)
	}
}

func observeIndicatorPlayback(led ledIndicator, peak int) {
	if led != nil {
		led.observePlaybackPeak(peak)
	}
}

func observeIndicatorMic(led ledIndicator, peak int) {
	if led != nil {
		led.observeMicPeak(peak)
	}
}

func closeIndicator(led ledIndicator) {
	if led != nil {
		led.close()
	}
}
