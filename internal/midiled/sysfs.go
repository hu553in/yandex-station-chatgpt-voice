package midiled

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// StationMidiModel is the device-tree model identifier for Yandex Station Midi (Cucumber DVT2).
	StationMidiModel = "Yandex Cucumber DVT2"

	// DefaultSysfsRoot is the Linux sysfs LED directory on Yandex Station Midi.
	DefaultSysfsRoot = "/sys/class/leds"

	// RingLEDCount is the number of RGB LEDs in the Station Midi light ring.
	RingLEDCount = 24

	// LogoLEDCount is the number of RGB LEDs in the Station Midi logo.
	LogoLEDCount = 6

	rgbChannels      = 3
	ringSyncCount    = 2
	ringGroup        = "ring"
	logoGroup        = "logo"
	attrTrigger      = "trigger"
	attrBrightness   = "brightness"
	logoSyncName     = "cucumber:logo:sync"
	ringTriggerName  = "ledfb-ring"
	logoTriggerName  = "ledfb-logo"
	manualTrigger    = "none"
	brightnessBufLen = 4
	decimalBase      = 10
)

// RGB holds 8-bit red, green, and blue channel intensities.
type RGB struct {
	R, G, B uint8
}

// Frame holds one complete LED frame for the 24-LED ring and 6-LED logo.
type Frame struct {
	Ring [RingLEDCount]RGB
	Logo [LogoLEDCount]RGB
}

// Backend abstracts low-level LED hardware ownership and frame commits.
type Backend interface {
	Acquire() error
	Render(frame Frame) error
	Release()
}

// ReadStationModel reads the Linux device-tree model string, or empty on non-matching hosts.
func ReadStationModel() string {
	model, err := os.ReadFile("/proc/device-tree/model")
	if err != nil {
		return ""
	}
	return string(model)
}

// IsStationMidiModel reports whether model matches the tested Station Midi board.
func IsStationMidiModel(model string) bool {
	return strings.TrimRight(model, "\x00\r\n") == StationMidiModel
}

type sysfsDevice struct {
	root         string
	hasLogo      bool
	acquired     bool
	hasLastFrame bool
	lastFrame    Frame
	ringFiles    [RingLEDCount][rgbChannels]*os.File
	logoFiles    [LogoLEDCount][rgbChannels]*os.File
	ringSync     [ringSyncCount]*os.File
	logoSync     *os.File
}

func newSysfsDevice(root string) *sysfsDevice {
	probeRingTrigger := channelPath(root, 0, ringGroup, 0, attrTrigger)
	probeRingBrightness := channelPath(root, 0, ringGroup, 0, attrBrightness)
	probeSync := filepath.Join(root, ringSyncName(0), attrBrightness)
	if !pathExists(probeRingTrigger) || !pathExists(probeRingBrightness) || !pathExists(probeSync) {
		return nil
	}
	hasLogo := pathExists(channelPath(root, 0, logoGroup, 0, attrTrigger)) &&
		pathExists(channelPath(root, 0, logoGroup, 0, attrBrightness)) &&
		pathExists(filepath.Join(root, logoSyncName, attrBrightness))
	return &sysfsDevice{root: root, hasLogo: hasLogo}
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func channelColorName(channel int) string {
	switch channel {
	case 0:
		return "red"
	case 1:
		return "green"
	default:
		return "blue"
	}
}

func channelPath(root string, channel int, group string, index int, attr string) string {
	return filepath.Join(
		root,
		"cucumber:"+channelColorName(channel)+":"+group+strconv.Itoa(index),
		attr,
	)
}

func ringSyncName(index int) string {
	if index == 0 {
		return "cucumber:ringA:sync"
	}
	return "cucumber:ringB:sync"
}

func writeSysfsText(path, value string) error {
	return os.WriteFile(path, []byte(value), 0)
}

func openSysfsWrite(path string) (*os.File, error) {
	//nolint:gosec // Fixed sysfs LED brightness path constructed from validated device indices.
	return os.OpenFile(path, os.O_WRONLY, 0)
}

func writeBrightness(f *os.File, value uint8) error {
	var buf [brightnessBufLen]byte
	out := strconv.AppendUint(buf[:0], uint64(value), decimalBase)
	out = append(out, '\n')
	_, err := f.WriteAt(out, 0)
	return err
}

func writeSyncFiles(files []*os.File, value uint8) error {
	var firstErr error
	for _, f := range files {
		if f == nil {
			continue
		}
		if err := writeBrightness(f, value); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func writeRGBFiles(files [rgbChannels]*os.File, c RGB) error {
	vals := [rgbChannels]uint8{c.R, c.G, c.B}
	for ch, f := range files {
		if f == nil {
			continue
		}
		if err := writeBrightness(f, vals[ch]); err != nil {
			return err
		}
	}
	return nil
}

// Acquire takes direct sysfs ownership of the ring and logo channels.
func (d *sysfsDevice) Acquire() error {
	if d.acquired {
		return nil
	}
	if err := d.openFiles(); err != nil {
		d.Release()
		return err
	}
	if err := d.setTriggers(manualTrigger, manualTrigger); err != nil {
		d.Release()
		return err
	}
	// Reset any stale batch state left by another writer before starting transactions.
	_ = writeSyncFiles(d.ringSync[:], 0)
	if d.logoSync != nil {
		_ = writeBrightness(d.logoSync, 0)
	}
	d.acquired = true
	d.hasLastFrame = false
	return nil
}

func (d *sysfsDevice) openFiles() error {
	for i := range RingLEDCount {
		for ch := range rgbChannels {
			f, err := openSysfsWrite(channelPath(d.root, ch, ringGroup, i, attrBrightness))
			if err != nil {
				return err
			}
			d.ringFiles[i][ch] = f
		}
	}
	for i := range ringSyncCount {
		f, err := openSysfsWrite(filepath.Join(d.root, ringSyncName(i), attrBrightness))
		if err != nil {
			return err
		}
		d.ringSync[i] = f
	}
	if !d.hasLogo {
		return nil
	}
	for i := range LogoLEDCount {
		for ch := range rgbChannels {
			f, err := openSysfsWrite(channelPath(d.root, ch, logoGroup, i, attrBrightness))
			if err != nil {
				return err
			}
			d.logoFiles[i][ch] = f
		}
	}
	f, err := openSysfsWrite(filepath.Join(d.root, logoSyncName, attrBrightness))
	if err != nil {
		return err
	}
	d.logoSync = f
	return nil
}

func (d *sysfsDevice) setTriggers(ringTrigger, logoTrigger string) error {
	var firstErr error
	for i := range RingLEDCount {
		for ch := range rgbChannels {
			if err := writeSysfsText(
				channelPath(d.root, ch, ringGroup, i, attrTrigger),
				ringTrigger,
			); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if !d.hasLogo {
		return firstErr
	}
	for i := range LogoLEDCount {
		for ch := range rgbChannels {
			if err := writeSysfsText(
				channelPath(d.root, ch, logoGroup, i, attrTrigger),
				logoTrigger,
			); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// Render atomically commits changed ring and logo channels using aw21036/aw2101x sync transactions.
func (d *sysfsDevice) Render(frame Frame) error {
	if !d.acquired {
		return nil
	}
	if !d.hasLastFrame || frame.Ring != d.lastFrame.Ring {
		if err := d.commitRing(frame.Ring); err != nil {
			return err
		}
	}
	if d.hasLogo && (!d.hasLastFrame || frame.Logo != d.lastFrame.Logo) {
		if err := d.commitLogo(frame.Logo); err != nil {
			return err
		}
	}
	d.lastFrame = frame
	d.hasLastFrame = true
	return nil
}

// aw21036 sync semantics: writing 1 begins a RAM batch; writing 0 flushes all 36 channels over I2C.
func (d *sysfsDevice) commitRing(ring [RingLEDCount]RGB) error {
	if err := writeSyncFiles(d.ringSync[:], 1); err != nil {
		_ = writeSyncFiles(d.ringSync[:], 0)
		return err
	}
	var writeErr error
	for i := range RingLEDCount {
		if d.hasLastFrame && ring[i] == d.lastFrame.Ring[i] {
			continue
		}
		if err := writeRGBFiles(d.ringFiles[i], ring[i]); err != nil {
			writeErr = err
			break
		}
	}
	commitErr := writeSyncFiles(d.ringSync[:], 0)
	if writeErr != nil {
		return writeErr
	}
	return commitErr
}

// aw2101x sync semantics match aw21036: 1 opens a batch, 0 commits it to hardware.
func (d *sysfsDevice) commitLogo(logo [LogoLEDCount]RGB) error {
	if d.logoSync == nil {
		return nil
	}
	if err := writeBrightness(d.logoSync, 1); err != nil {
		_ = writeBrightness(d.logoSync, 0)
		return err
	}
	var writeErr error
	for i := range LogoLEDCount {
		if d.hasLastFrame && logo[i] == d.lastFrame.Logo[i] {
			continue
		}
		if err := writeRGBFiles(d.logoFiles[i], logo[i]); err != nil {
			writeErr = err
			break
		}
	}
	commitErr := writeBrightness(d.logoSync, 0)
	if writeErr != nil {
		return writeErr
	}
	return commitErr
}

// Release commits an all-zero frame to hardware, closes descriptors, and restores ledfb triggers.
func (d *sysfsDevice) Release() {
	d.clearAndCloseRing()
	d.clearAndCloseLogo()
	_ = d.setTriggers(ringTriggerName, logoTriggerName)
	d.acquired = false
	d.hasLastFrame = false
}

func (d *sysfsDevice) clearAndCloseRing() {
	_ = writeSyncFiles(d.ringSync[:], 1)
	for i := range RingLEDCount {
		for ch := range rgbChannels {
			if f := d.ringFiles[i][ch]; f != nil {
				_ = writeBrightness(f, 0)
				_ = f.Close()
				d.ringFiles[i][ch] = nil
			}
		}
	}
	_ = writeSyncFiles(d.ringSync[:], 0)
	for i := range ringSyncCount {
		if f := d.ringSync[i]; f != nil {
			_ = f.Close()
			d.ringSync[i] = nil
		}
	}
}

func (d *sysfsDevice) clearAndCloseLogo() {
	if d.logoSync != nil {
		_ = writeBrightness(d.logoSync, 1)
	}
	for i := range LogoLEDCount {
		for ch := range rgbChannels {
			if f := d.logoFiles[i][ch]; f != nil {
				_ = writeBrightness(f, 0)
				_ = f.Close()
				d.logoFiles[i][ch] = nil
			}
		}
	}
	if d.logoSync != nil {
		_ = writeBrightness(d.logoSync, 0)
		_ = d.logoSync.Close()
		d.logoSync = nil
	}
}
