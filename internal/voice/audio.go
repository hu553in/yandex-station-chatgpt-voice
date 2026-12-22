package voice

// #include <stdlib.h>
import "C"

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gen2brain/malgo"
	"github.com/hraban/opus"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/samplebuilder"
)

const playbackQueueFrames = 12
const stereoFrameBytes = stereoChannels * pcmSampleBytes

const captureSampleRate = 16000
const playbackSampleRate = 48000
const stereoChannels = 2
const pcmSampleBytes = 2
const captureBitrate = 24000
const maxOpusSamples = 5760
const playbackDrainTimeout = 2 * time.Second
const cueTimeout = 2 * time.Second
const cueVolume = 0.3

var errCueTimeout = errors.New("voice cue playback timed out")

type cueFrequency float64

const (
	readyCueFrequency   cueFrequency = 880
	endCueFrequency     cueFrequency = 440
	failureCueFrequency cueFrequency = 660
)

const captureSamples = 320
const samplesPerFrame = 960
const frameDuration = 20 * time.Millisecond
const reorderDelay = 3 * frameDuration

type captureFrame struct {
	epoch, sequence uint64
	pcm             [captureSamples]int16
}

type playbackBlock struct {
	epoch uint64
	used  int
	pcm   [samplesPerFrame * 2]int16
}

type mediaCounters struct {
	micEncoded     atomic.Uint64
	micWrites      atomic.Uint64
	remoteRTP      atomic.Uint64
	remoteDecoded  atomic.Uint64
	playbackFrames atomic.Uint64
}

type audio struct {
	epoch         *stationEpoch
	mu            sync.Mutex
	native        *malgo.Device
	nativeContext *malgo.AllocatedContext
	playback      chan playbackBlock
	playbackDrops atomic.Uint64
	media         mediaCounters
	queueMu       sync.Mutex
	finishing     atomic.Bool
	drained       chan struct{}
	ackDrain      func()
	stopping      atomic.Bool
	current       playbackBlock
	currentAt     int
}

func newAudio(epoch *stationEpoch) *audio {
	drained := make(chan struct{})
	return &audio{
		epoch:    epoch,
		playback: make(chan playbackBlock, playbackQueueFrames),
		drained:  drained,
		ackDrain: sync.OnceFunc(func() { close(drained) }),
	}
}

func (a *audio) finish(ctx context.Context) error {
	a.queueMu.Lock()
	a.finishing.Store(true)
	a.queueMu.Unlock()
	deadline := time.NewTimer(playbackDrainTimeout)
	defer deadline.Stop()
	select {
	case <-ctx.Done():
	case <-a.drained:
	case <-deadline.C:
		select {
		case <-ctx.Done():
		case <-a.drained:
		default:
			return fmt.Errorf("%w: playback did not finish received audio within 2 seconds", errStationAudio)
		}
	}
	return context.Cause(ctx)
}

func (a *audio) open() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.epoch.allowed() {
		return context.Cause(a.epoch.ctx)
	}
	c, err := malgo.InitContext([]malgo.Backend{malgo.BackendAlsa}, malgo.ContextConfig{}, nil)
	if err != nil {
		return fmt.Errorf("%w: cannot initialize ALSA playback: %w", errStationAudio, err)
	}
	a.nativeContext = c
	cfg := malgo.DefaultDeviceConfig(malgo.Playback)
	cfg.Playback.Format = malgo.FormatS16
	cfg.Playback.Channels = 2
	cfg.SampleRate = 48000
	cfg.PeriodSizeInFrames = samplesPerFrame
	var id malgo.DeviceID
	copy(id[:], "default")
	cfg.Playback.DeviceID = id.Pointer()
	defer C.free(cfg.Playback.DeviceID)
	a.native, err = malgo.InitDevice(c.Context, cfg, malgo.DeviceCallbacks{Data: a.callback, Stop: func() {
		if !a.stopping.Load() {
			a.epoch.revoke(fmt.Errorf("%w: playback device stopped", errStationAudio))
		}
	}})
	if err != nil {
		return fmt.Errorf("%w: cannot open ALSA default PCM: %w", errStationAudio, err)
	}
	if !a.epoch.allowed() {
		return context.Cause(a.epoch.ctx)
	}
	if startErr := a.native.Start(); startErr != nil {
		return fmt.Errorf("%w: cannot start playback: %w", errStationAudio, startErr)
	}
	return nil
}

func (a *audio) close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopping.Store(true)
	var err error
	if a.native != nil {
		err = a.native.Stop()
		a.native.Uninit()
		a.native = nil
	}
	if a.nativeContext != nil {
		err = errors.Join(err, a.nativeContext.Uninit())
		a.nativeContext.Free()
		a.nativeContext = nil
	}
	if err != nil {
		return fmt.Errorf("%w: ALSA playback did not close cleanly: %w", errStationAudio, err)
	}
	return nil
}

func (a *audio) callback(output, _ []byte, frames uint32) {
	clear(output)
	if !a.epoch.allowed() {
		return
	}
	if a.finishing.Load() && a.currentAt >= a.current.used && len(a.playback) == 0 {
		a.ackDrain()
		return
	}
	var copied uint32
	var peak int
	for i := range min(int(frames), len(output)/stereoFrameBytes) {
		if !a.epoch.allowed() {
			clear(output)
			return
		}
		for attempt := 0; a.currentAt >= a.current.used && attempt < cap(a.playback); attempt++ {
			select {
			case block := <-a.playback:
				if block.epoch != a.epoch.number {
					continue
				}
				a.current = block
				a.currentAt = 0
			default:
				attempt = cap(a.playback)
			}
		}
		if a.currentAt >= a.current.used {
			continue
		}
		left, right := a.current.pcm[a.currentAt*2], a.current.pcm[a.currentAt*2+1]
		peak = max(peak, int(left), -int(left), int(right), -int(right))
		binary.LittleEndian.PutUint16(output[i*4:], uint16(left))
		binary.LittleEndian.PutUint16(output[i*4+2:], uint16(right))
		a.currentAt++
		copied++
	}
	if !a.epoch.allowed() {
		clear(output)
		return
	}
	if copied != 0 {
		a.media.playbackFrames.Add(uint64(copied))
		observeIndicatorPlayback(a.epoch.led, peak)
	}
}

//nolint:gocognit,nilerr // Keep capture admission ordered; cancellation is carried by the owning epoch.
func (a *audio) send(ctx context.Context, track *webrtc.TrackLocalStaticSample, input <-chan captureFrame) error {
	encoder, err := opus.NewEncoder(captureSampleRate, 1, opus.AppVoIP)
	if err != nil {
		return fmt.Errorf("%w: cannot initialize Opus encoder", errStationAudio)
	}
	if encoder.SetBitrate(captureBitrate) != nil {
		return fmt.Errorf("%w: cannot configure Opus encoder", errStationAudio)
	}
	// Default Opus complexity exceeded the 20 ms frame budget on a Mini 2 (issue #13).
	if encoder.SetComplexity(0) != nil {
		return fmt.Errorf("%w: cannot set Opus encoder complexity", errStationAudio)
	}
	compressor := stationMicCompressor()
	var packet [4000]byte
	var expected uint64
	haveFrame := false
	for {
		var frame captureFrame
		select {
		case <-ctx.Done():
			return nil
		case next, ok := <-input:
			if !ok {
				return nil
			}
			frame = next
		}
		if frame.epoch != a.epoch.number || !a.epoch.allowed() || ctx.Err() != nil {
			return nil
		}
		if haveFrame && frame.sequence != expected {
			return fmt.Errorf("%w: processed capture discontinuity", errStationAudio)
		}
		expected = frame.sequence + 1
		haveFrame = true
		compressor.process(frame.pcm[:])
		if a.epoch.led != nil {
			observeIndicatorMic(a.epoch.led, pcmPeak(frame.pcm[:]))
		}
		n, encodeErr := encoder.Encode(frame.pcm[:], packet[:])
		if encodeErr != nil {
			return fmt.Errorf("%w: Opus capture encoding failed", errStationAudio)
		}
		a.media.micEncoded.Add(1)
		if !a.epoch.allowed() || ctx.Err() != nil {
			return nil
		}
		if writeSampleErr := track.WriteSample(
			media.Sample{Data: packet[:n], Duration: frameDuration},
		); writeSampleErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			return errors.New("audio transport send failed")
		}
		a.media.micWrites.Add(1)
	}
}

func pcmPeak(pcm []int16) int {
	peak := 0
	for _, s := range pcm {
		peak = max(peak, int(s), -int(s))
	}
	return peak
}

func (a *audio) queueDecoded(pcm []int16) {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	if !a.epoch.allowed() || a.finishing.Load() {
		return
	}
	for len(pcm) > 0 {
		n := min(len(pcm), samplesPerFrame*stereoChannels)
		block := playbackBlock{epoch: a.epoch.number, used: n / stereoChannels}
		copy(block.pcm[:], pcm[:n])
		pcm = pcm[n:]
		select {
		case a.playback <- block:
		default:
			a.playbackDrops.Add(1)
		}
	}
}

func cuePCM(frequency cueFrequency) []int16 {
	const toneFrames = playbackSampleRate * 150 / 1000
	const gapFrames = playbackSampleRate * 50 / 1000
	const fadeFrames = playbackSampleRate * 10 / 1000
	tone := make([]int16, toneFrames*stereoChannels)
	for i := range toneFrames {
		gain := cueVolume * min(1, float64(i)/fadeFrames, float64(toneFrames-1-i)/fadeFrames)
		sample := int16(gain * math.Sin(2*math.Pi*float64(frequency)*float64(i)/playbackSampleRate) * math.MaxInt16)
		tone[i*2], tone[i*2+1] = sample, sample
	}
	if frequency != failureCueFrequency {
		return tone
	}
	pcm := make([]int16, (2*toneFrames+gapFrames)*stereoChannels)
	copy(pcm, tone)
	copy(pcm[(toneFrames+gapFrames)*stereoChannels:], tone)
	return pcm
}

func playCue(parent context.Context, frequency cueFrequency) (bool, error) {
	ctx, cancel := context.WithTimeoutCause(parent, cueTimeout, errCueTimeout)
	defer cancel()
	if ctx.Err() != nil {
		return false, context.Cause(ctx)
	}
	pcm := cuePCM(frequency)
	data := make([]byte, len(pcm)*pcmSampleBytes)
	for i, sample := range pcm {
		binary.LittleEndian.PutUint16(data[i*2:], uint16(sample))
	}
	cmd := exec.CommandContext(
		ctx,
		"/usr/bin/aplay",
		"-q",
		"-D",
		"default",
		"-t",
		"raw",
		"-f",
		"S16_LE",
		"-r",
		"48000",
		"-c",
		"2",
	)
	return runCue(ctx, cmd, data)
}

func runCue(ctx context.Context, cmd *exec.Cmd, data []byte) (bool, error) {
	cmd.Stdin = cueInput{ctx: ctx, pcm: bytes.NewReader(data)}
	var killed atomic.Bool
	if cancel := cmd.Cancel; cancel != nil {
		cmd.Cancel = func() error {
			err := cancel()
			killed.Store(err == nil)
			return err
		}
	}
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	if cause := context.Cause(ctx); cause != nil {
		var status syscall.WaitStatus
		if killed.Load() && cmd.ProcessState != nil {
			status, _ = cmd.ProcessState.Sys().(syscall.WaitStatus)
		}
		// CommandContext uses SIGKILL to stop the player.
		if status.Signal() == syscall.SIGKILL || errors.Is(err, ctx.Err()) || errors.Is(err, cause) {
			return cmd.Process != nil, cause
		}
	}
	return cmd.Process != nil, fmt.Errorf("cannot play voice cue: %w", err)
}

type cueInput struct {
	ctx context.Context
	pcm *bytes.Reader
}

func (input cueInput) Read(p []byte) (int, error) {
	if err := context.Cause(input.ctx); err != nil {
		return 0, err
	}
	return input.pcm.Read(p)
}

type paddingOpusDepacketizer struct {
	codecs.OpusPacket
}

func (p *paddingOpusDepacketizer) Unmarshal(payload []byte) ([]byte, error) {
	// Accept padding so a depacketizer error cannot skip buffered media during purge.
	if len(payload) == 0 {
		return nil, nil
	}
	return p.OpusPacket.Unmarshal(payload)
}

//nolint:cyclop,funlen,gocognit,gocyclo // Keep RTP reorder, decoder history, PLC, and cancellation flush in one ordered receiver.
func (a *audio) receive(ctx context.Context, track *webrtc.TrackRemote) (result error) {
	codec := track.Codec()
	if codec.MimeType != webrtc.MimeTypeOpus || codec.ClockRate != 48000 || codec.Channels != 2 {
		return errors.New("unsupported remote audio codec")
	}
	decoder, err := opus.NewDecoder(playbackSampleRate, stereoChannels)
	if err != nil {
		return errors.New("cannot initialize Opus decoder")
	}
	pcm := make([]int16, maxOpusSamples*stereoChannels)
	var lastReleased uint16
	haveReleased := false
	var nextTimestamp uint32
	havePacket := false
	arrivals := make(map[uint16]time.Time)
	buffer := samplebuilder.New(uint16(reorderDelay/frameDuration), &paddingOpusDepacketizer{}, playbackSampleRate,
		samplebuilder.WithMaxTimeDelay(reorderDelay),
		samplebuilder.WithPacketReleaseHandler(func(packet *rtp.Packet) {
			delete(arrivals, packet.SequenceNumber)
			lastReleased = packet.SequenceNumber
			haveReleased = true
		}))
	drain := func() error {
		for sample := buffer.Pop(); sample != nil; sample = buffer.Pop() {
			if len(sample.Data) == 0 {
				continue
			}
			//nolint:nestif // Conceal small gaps or reset discontinuities before decoding the current packet.
			if havePacket {
				gap := int32(sample.PacketTimestamp - nextTimestamp)
				if gap > 0 && gap <= 3*samplesPerFrame && gap%samplesPerFrame == 0 {
					for i := int32(0); i < gap; i += samplesPerFrame {
						if decoder.DecodePLC(pcm[:samplesPerFrame*2:samplesPerFrame*2]) != nil {
							//nolint:staticcheck // Station and Opus are proper names in established user-visible diagnostics.
							return errors.New("Opus loss concealment failed")
						}
						a.queueDecoded(pcm[:samplesPerFrame*2])
					}
				} else if gap != 0 {
					decoder, err = opus.NewDecoder(playbackSampleRate, stereoChannels)
					if err != nil {
						return errors.New("cannot replace Opus decoder after discontinuity")
					}
				}
			}
			n, decodeErr := decoder.Decode(sample.Data, pcm)
			if decodeErr != nil {
				return errors.New("invalid remote Opus packet")
			}
			a.media.remoteDecoded.Add(1)
			nextTimestamp = sample.PacketTimestamp + uint32(n)
			havePacket = true
			a.queueDecoded(pcm[:n*2])
		}
		return nil
	}
	defer func() {
		//nolint:errorlint // Only the exact sentinel is benign; wrapped or joined failures must remain failures.
		if context.Cause(ctx) == errProtocolHangup && a.epoch.allowed() {
			buffer.Flush()
			result = errors.Join(result, drain())
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = track.SetReadDeadline(time.Now()) })
	defer stop()
	for {
		var deadline time.Time
		for _, arrived := range arrivals {
			if deadline.IsZero() || arrived.Add(reorderDelay).Before(deadline) {
				deadline = arrived.Add(reorderDelay)
			}
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			buffer.Flush()
			if drainErr := drain(); drainErr != nil {
				return drainErr
			}
			continue
		}
		if setReadDeadlineErr := track.SetReadDeadline(deadline); setReadDeadlineErr != nil {
			return errors.New("cannot set remote audio deadline")
		}
		if !a.epoch.allowed() || ctx.Err() != nil {
			return nil
		}
		packet, _, readRTPErr := track.ReadRTP()
		if readRTPErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			if timeout, ok := errors.AsType[net.Error](readRTPErr); ok && timeout.Timeout() {
				continue
			}
			return errors.New("remote audio stream ended")
		}
		a.media.remoteRTP.Add(1)
		if haveReleased && int16(packet.SequenceNumber-lastReleased) <= 0 {
			continue
		}
		if len(packet.Payload) == 0 && !packet.Padding {
			return errors.New("invalid remote Opus packet")
		}
		if _, pending := arrivals[packet.SequenceNumber]; !pending {
			arrivals[packet.SequenceNumber] = time.Now()
		}
		buffer.Push(packet)
		if packetDrainErr := drain(); packetDrainErr != nil {
			return packetDrainErr
		}
	}
}
