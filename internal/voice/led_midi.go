//go:build linux && midi_led

package voice

import "yandex-station-chatgpt-voice/internal/midiled"

type midiLEDAdapter struct {
	controller *midiled.Controller
}

func newStationLED() ledIndicator {
	c := midiled.NewForStation()
	if c == nil {
		return nil
	}
	return midiLEDAdapter{controller: c}
}

func (a midiLEDAdapter) setMode(mode ledMode) {
	switch mode {
	case ledIdle:
		a.controller.SetMode(midiled.ModeIdle)
	case ledConnecting:
		a.controller.SetMode(midiled.ModeConnecting)
	case ledActive:
		a.controller.SetMode(midiled.ModeActive)
	case ledError:
		a.controller.SetMode(midiled.ModeError)
	case ledFadeOut:
		a.controller.SetMode(midiled.ModeFadeOut)
	}
}

func (a midiLEDAdapter) observePlaybackPeak(peak int) {
	a.controller.ObservePlaybackPeak(peak)
}

func (a midiLEDAdapter) observeMicPeak(peak int) {
	a.controller.ObserveMicPeak(peak)
}

func (a midiLEDAdapter) close() {
	a.controller.Close()
}
