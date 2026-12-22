//go:build !linux || !midi_led

package voice

func newStationLED() ledIndicator { return nil }
