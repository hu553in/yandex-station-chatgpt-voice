package voice

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hraban/opus"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

func toneFrame(epoch uint64, frame int, hz float64) captureFrame {
	//nolint:gosec // Fixture indices and payload lengths are bounded by the literal test cases.
	f := captureFrame{epoch: epoch, sequence: uint64(frame)}
	for i := range f.pcm {
		f.pcm[i] = int16(12000 * math.Sin(2*math.Pi*hz*float64(frame*captureSamples+i)/16000))
	}
	return f
}

func tonePower(pcm []byte, hz float64) float64 {
	var sine, cosine float64
	for i := range len(pcm) / 4 {
		//nolint:gosec // PCM uses the same 16 bits for signed samples and little-endian words.
		sample := float64(int16(binary.LittleEndian.Uint16(pcm[i*4:])))
		angle := 2 * math.Pi * hz * float64(i) / 48000
		sine += sample * math.Sin(angle)
		cosine += sample * math.Cos(angle)
	}
	return sine*sine + cosine*cosine
}

func goodTone(pcm []byte, want, other float64) bool {
	var energy float64
	for i := 0; i < len(pcm); i += 2 {
		//nolint:gosec // PCM uses the same 16 bits for signed samples and little-endian words.
		v := float64(int16(binary.LittleEndian.Uint16(pcm[i:])))
		energy += v * v
	}
	return energy/float64(len(pcm)/2) > 1e6 && tonePower(pcm, want) > 10*tonePower(pcm, other)
}

func allZero(data []byte) bool {
	for _, b := range data {
		if b != 0 {
			return false
		}
	}
	return true
}

type paddingOpusPayloader struct {
	codecs.OpusPayloader

	frames  int
	padding func()
}

func (p *paddingOpusPayloader) Payload(mtu uint16, payload []byte) [][]byte {
	if p.frames == 30 {
		p.padding()
	}
	p.frames++
	return p.OpusPayloader.Payload(mtu, payload)
}

func TestPlaybackBoundsAndRevocation(t *testing.T) {
	e := newStationEpoch(t.Context(), 1)
	defer e.revoke(context.Canceled)
	a := e.output
	pcm := make([]int16, samplesPerFrame*2)
	for i := range pcm {
		pcm[i] = 1000
	}
	if mini1PlaybackQueueFrames*frameDuration >= playbackDrainTimeout {
		t.Fatal("Mini playback queue exceeds the drain timeout")
	}
	capacity := cap(a.playback)
	for range capacity + 2 {
		a.queueDecoded(pcm)
	}
	if len(a.playback) != capacity || a.playbackDrops.Load() != 2 {
		t.Fatal("playback queue is not bounded")
	}
	output := make([]byte, 480*4)
	a.callback(output, nil, 480)
	if allZero(output) {
		t.Fatal("consumed PCM produced no output")
	}
	e.revoke(errAlicePriority)
	a.queueDecoded(pcm)
	a.callback(output, nil, 480)
	if !allZero(output) {
		t.Fatal("revoked current or queued PCM escaped")
	}
	for _, state := range []string{"idle", "listening", "speaking", "responding"} {
		if _, err := decodeEvent(
			testEnvelope(t, `{"type":"state_update","payload":{"new_state":"`+state+`"}}`),
		); err != nil {
			t.Fatal(err)
		}
		a.callback(output, nil, 480)
		if !allZero(output) {
			t.Fatal("late server state reopened playback")
		}
	}
	if got := a.media.playbackFrames.Load(); got != 480 {
		t.Fatalf("playback counted %d PCM frames, want only the 480 frames copied before revocation", got)
	}
}

func TestPlaybackSetupCancellationIsNotANativeFault(t *testing.T) {
	e := newStationEpoch(t.Context(), 1)
	timeout := errors.New("voice connection setup timed out")
	e.revoke(timeout)
	if err := e.output.open(); !errors.Is(err, timeout) || errors.Is(err, errStationAudio) {
		t.Fatal("setup cancellation became a fatal native audio error", err)
	}
}

func TestCuePCMHasDistinctFadedTones(t *testing.T) {
	const toneFrames = 7200
	const toneBytes = toneFrames * 4
	const gapBytes = 2400 * 4
	for _, tc := range []struct {
		name      string
		cue       cueFrequency
		frequency float64
		pulses    int
	}{
		{"ready", readyCueFrequency, 880, 1},
		{"completion", endCueFrequency, 440, 1},
		{"failure", failureCueFrequency, 660, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pcm := cuePCM(tc.cue, 150*time.Millisecond, cueVolume)
			data := make([]byte, len(pcm)*2)
			if len(data) != tc.pulses*toneBytes+(tc.pulses-1)*gapBytes {
				t.Fatal("cue does not have the expected duration at 48 kHz stereo")
			}
			for i, sample := range pcm {
				if sample > 9831 || sample < -9831 {
					t.Fatal("cue exceeds 0.3 volume")
				}
				if i%2 == 1 && sample != pcm[i-1] {
					t.Fatal("cue stereo channels differ")
				}
				//nolint:gosec // PCM uses the same 16 bits for signed samples and little-endian words.
				binary.LittleEndian.PutUint16(data[i*2:], uint16(sample))
			}
			for pulse := range tc.pulses {
				offset := pulse * (toneBytes + gapBytes)
				tone := data[offset : offset+toneBytes]
				var energy float64
				for i := range toneFrames {
					sample := float64(pcm[offset/2+i*2])
					energy += sample * sample
				}
				energyAtFrequency := 2 * tonePower(tone, tc.frequency) / toneFrames
				if energy/toneFrames <= 1e6 || energyAtFrequency <= 0.9*energy ||
					!allZero(tone[:4]) || !allZero(tone[len(tone)-4:]) {
					t.Fatal("cue is not the expected distinct faded tone")
				}
			}
			if tc.pulses == 2 && !allZero(data[toneBytes:toneBytes+gapBytes]) {
				t.Fatal("the two failure tones must be separated by silence")
			}
		})
	}
}

func TestMiniReadyMelodyWaitsForPlayback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newStationEpoch(t.Context(), 1)
		defer e.revoke(context.Canceled)
		a := e.output
		a.cuePlayer = mini1CuePlayer
		a.playback = make(chan playbackBlock, mini1PlaybackQueueFrames)
		done := make(chan error, 1)
		go func() {
			_, err := a.playReadyCue(t.Context())
			done <- err
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("cue returned before playback")
		default:
		}

		// 680 ms of stereo PCM, then one frame to consume the drain marker.
		const melodyFrames = 32640
		pcm := make([]byte, (melodyFrames+1)*stereoFrameBytes)
		a.callback(pcm, nil, melodyFrames+1)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		slice := func(fromMS, toMS int) []byte {
			const bytesPerMS = playbackSampleRate * stereoFrameBytes / 1000
			return pcm[fromMS*bytesPerMS : toMS*bytesPerMS]
		}
		if !allZero(slice(0, 60)) || !allZero(slice(200, 245)) || !allZero(slice(460, 680)) {
			t.Fatal("the two notes must have quiet lead, transition and drain intervals")
		}
		first, second := slice(60, 200), slice(245, 460)
		if tonePower(first, 523.25) <= tonePower(first, 783.99) ||
			tonePower(second, 783.99) <= tonePower(second, 523.25) {
			t.Fatal("expected an ascending two-note cue")
		}
	})
}

func TestCanceledCueDoesNotStartPlayback(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(errAlicePriority)
	if started, err := playCue(ctx, failureCueFrequency); started || !errors.Is(err, errAlicePriority) {
		t.Fatal("canceled cue attempted playback", err)
	}
}

func TestCuePlayerLaunchStatus(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(errAlicePriority)
	t.Run("failed launch", func(t *testing.T) {
		invalid := exec.CommandContext(t.Context(), "/dev/null/player")
		if started, err := runCue(ctx, invalid, nil); started || !errors.Is(err, syscall.ENOTDIR) {
			t.Fatal("player launch failure was hidden or reported as started", started, err)
		}
	})
	for _, tc := range []struct {
		name     string
		player   *exec.Cmd
		exitCode int
	}{
		{"nonzero exit", exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 7"), 7},
		{"signal termination", exec.CommandContext(t.Context(), "/bin/sh", "-c", `kill -TERM "$$"`), -1},
		{"independent SIGKILL", exec.CommandContext(t.Context(), "/bin/sh", "-c", `kill -KILL "$$"`), -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, err := runCue(ctx, tc.player, nil)
			exit, ok := errors.AsType[*exec.ExitError](err)
			if !started || !ok || exit.ExitCode() != tc.exitCode {
				t.Fatal("launched player lost its exit status", started, err)
			}
		})
	}
}

type cueCancelWriter struct{ cancel context.CancelCauseFunc }

func (w cueCancelWriter) Write(p []byte) (int, error) {
	w.cancel(errAlicePriority)
	return len(p), nil
}

func TestCueCancellationStopsRunningPlayer(t *testing.T) {
	deadline, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancelCause(deadline)
	defer cancel(context.Canceled)
	player := exec.CommandContext(ctx, "/bin/sh", "-c", `printf ready; kill -STOP "$$"`)
	player.Stdout = cueCancelWriter{cancel: cancel}
	if started, err := runCue(ctx, player, nil); !started || !errors.Is(err, errAlicePriority) {
		t.Fatal("player killed during cancellation lost the cancellation cause", started, err)
	}
}

func TestCuePlayerReceivesOnlyAllowedPCM(t *testing.T) {
	pcm := []byte{1, 0, 2, 0}
	for _, tc := range []struct {
		name  string
		cause error
		want  []byte
	}{
		{name: "live", want: pcm},
		{name: "revoked before reading stdin", cause: errAlicePriority},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputCtx, cancel := context.WithCancelCause(t.Context())
			defer cancel(context.Canceled)
			if tc.cause != nil {
				cancel(tc.cause)
			}
			var received bytes.Buffer
			player := exec.CommandContext(t.Context(), "/bin/cat")
			player.Stdout = &received
			started, err := runCue(inputCtx, player, pcm)
			if !started || !errors.Is(err, tc.cause) || !bytes.Equal(received.Bytes(), tc.want) {
				t.Fatal("unexpected player input or result", received.Bytes(), started, err)
			}
		})
	}
}

func TestProductionAudioOverLocalPion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	a, b := localPeer(ctx, t), localPeer(ctx, t)
	paddingSent := make(chan error, 2)
	for _, p := range []*peer{a, b} {
		track, err := webrtc.NewTrackLocalStaticSample(
			p.mic.Codec(),
			p.mic.ID(),
			p.mic.StreamID(),
			webrtc.WithPayloader(func(webrtc.RTPCodecCapability) (rtp.Payloader, error) {
				return &paddingOpusPayloader{padding: func() { paddingSent <- p.mic.GeneratePadding(1) }}, nil
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		if replaceTrackErr := p.pc.GetSenders()[0].ReplaceTrack(track); replaceTrackErr != nil {
			t.Fatal(replaceTrackErr)
		}
		p.mic = track
	}
	connectLocalPeers(ctx, t, a, b)
	epochA, epochB := newStationEpoch(ctx, 1), newStationEpoch(ctx, 2)
	audioA, audioB := epochA.output, epochB.output
	inputA, inputB := make(chan captureFrame, 150), make(chan captureFrame, 150)
	var workers sync.WaitGroup
	failures := make(chan error, 4)
	for _, endpoint := range []struct {
		p     *peer
		audio *audio
		input <-chan captureFrame
	}{{a, audioA, inputA}, {b, audioB, inputB}} {
		workers.Go(func() {
			if err := endpoint.audio.send(ctx, endpoint.p.mic, endpoint.input); err != nil {
				failures <- err
			}
		})
		workers.Go(func() {
			select {
			case track := <-endpoint.p.tracks:
				if err := endpoint.audio.receive(ctx, track); err != nil {
					failures <- err
				}
			case <-ctx.Done():
			}
		})
	}
	t.Cleanup(func() { cancel(); _ = a.close(); _ = b.close(); workers.Wait() })
	ticker := time.NewTicker(frameDuration)
	defer ticker.Stop()
	outputA, outputB := make([]byte, samplesPerFrame*4), make([]byte, samplesPerFrame*4)
	goodA, goodB, afterPaddingA, afterPaddingB := 0, 0, 0, 0
	for frame := range 120 {
		select {
		case <-ticker.C:
		case err := <-failures:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal("local media timeout")
		}
		inputA <- toneFrame(1, frame, 440)
		inputB <- toneFrame(2, frame, 880)
		audioA.callback(outputA, nil, samplesPerFrame)
		audioB.callback(outputB, nil, samplesPerFrame)
		if frame >= 15 {
			if goodTone(outputA, 880, 440) {
				goodA++
				if frame >= 45 {
					afterPaddingA++
				}
			}
			if goodTone(outputB, 440, 880) {
				goodB++
				if frame >= 45 {
					afterPaddingB++
				}
			}
		}
	}
	for range 2 {
		select {
		case err := <-paddingSent:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("bidirectional padding not sent")
		}
	}
	if goodA < 75 || goodB < 75 || afterPaddingA < 60 || afterPaddingB < 60 {
		t.Fatalf("short decoded tones: A %d/%d B %d/%d", goodA, afterPaddingA, goodB, afterPaddingB)
	}
	epochA.revoke(errAlicePriority)
	for frame := range 3 {
		<-ticker.C
		inputA <- toneFrame(1, frame+120, 440)
		inputB <- toneFrame(2, frame+120, 880)
		audioA.callback(outputA, nil, samplesPerFrame)
		audioB.callback(outputB, nil, samplesPerFrame)
		if !allZero(outputA) {
			t.Fatal("native priority leaked playback")
		}
	}
	cancel()
	if err := a.close(); err != nil {
		t.Fatal(err)
	}
	if err := b.close(); err != nil {
		t.Fatal(err)
	}
	if err := a.close(); err != nil {
		t.Fatal(err)
	}
	workers.Wait()
	for _, stats := range []*mediaCounters{&audioA.media, &audioB.media} {
		writes, encoded := stats.micWrites.Load(), stats.micEncoded.Load()
		if writes == 0 || writes > encoded {
			t.Fatalf("unexpected microphone counts: %d writes after %d encodes", writes, encoded)
		}
		received, decoded := stats.remoteRTP.Load(), stats.remoteDecoded.Load()
		if decoded == 0 || decoded > received || stats.playbackFrames.Load() == 0 {
			t.Fatalf("unexpected playback counts: %d RTP packets, %d decodes, %d PCM frames",
				received, decoded, stats.playbackFrames.Load())
		}
	}
	t.Logf(
		"16k mono Opus to 48k stereo playback through local SRTP, A %d tone frames, B %d tone frames; padding and irreversible native priority passed",
		goodA,
		goodB,
	)
}

func TestRemoteDecoderReplacedOnTimestampDiscontinuity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a, b := localPeer(ctx, t), localPeer(ctx, t)
	connectLocalPeers(ctx, t, a, b)
	e := newStationEpoch(ctx, 1)
	defer e.revoke(context.Canceled)
	done := make(chan error, 1)
	go func() {
		select {
		case track := <-a.tracks:
			done <- e.output.receive(e.ctx, track)
		case <-ctx.Done():
			done <- ctx.Err()
		}
	}()
	t.Cleanup(func() { cancel(); _ = a.close(); _ = b.close(); <-done })
	encoder, err := opus.NewEncoder(16000, 1, opus.AppVoIP)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		f := toneFrame(1, i, 440)
		var packet [4000]byte
		n, encodeErr := encoder.Encode(f.pcm[:], packet[:])
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		duration := frameDuration
		if i == 0 {
			duration = 200 * time.Millisecond
		}
		if writeSampleErr := b.mic.WriteSample(
			media.Sample{Data: packet[:n], Duration: duration},
		); writeSampleErr != nil {
			t.Fatal(writeSampleErr)
		}
	}
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for len(e.output.playback) < 3 {
		select {
		case operationErr := <-done:
			done <- operationErr
			t.Fatalf("decoder did not survive timestamp gap: %v", operationErr)
		case <-deadline.C:
			t.Fatal("decoded audio after gap missing")
		case <-tick.C:
		}
	}
}

func TestCaptureUses48kRTPClockAndStopsOnRevocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a, b := localPeer(ctx, t), localPeer(ctx, t)
	connectLocalPeers(ctx, t, a, b)
	e := newStationEpoch(ctx, 11)
	defer e.revoke(context.Canceled)
	input := make(chan captureFrame, 20)
	for i := range cap(input) {
		input <- toneFrame(11, i, 440)
	}
	done := make(chan error, 1)
	go func() { done <- e.output.send(e.ctx, a.mic, input) }()
	t.Cleanup(func() { e.revoke(context.Canceled); _ = a.close(); _ = b.close() })
	var track *webrtc.TrackRemote
	select {
	case track = <-b.tracks:
	case <-ctx.Done():
		t.Fatal("no microphone RTP")
	}
	if err := track.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	first, _, err := track.ReadRTP()
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := track.ReadRTP()
	if err != nil {
		t.Fatal(err)
	}
	if second.Timestamp-first.Timestamp != 960 {
		t.Fatalf("wrong RTP clock increment %d", second.Timestamp-first.Timestamp)
	}
	e.revoke(errAlicePriority)
	select {
	case operationErr := <-done:
		if operationErr != nil {
			t.Fatal(operationErr)
		}
	case <-time.After(time.Second):
		t.Fatal("revoked microphone sender did not finish")
	}
}

func TestRemoteAudioReorderingAndLoss(t *testing.T) {
	for _, tc := range []struct {
		name    string
		start   uint16
		arrival []int
		want    []int
		padding bool
	}{
		{"reordered", 100, []int{0, 2, 1, 3}, []int{0, 1, 2, 3}, false},
		{"duplicate", 100, []int{0, 2, 1, 1, 3}, []int{0, 1, 2, 3}, false},
		{"sequence wrap", 65534, []int{0, 2, 1, 3}, []int{0, 1, 2, 3}, false},
		{"missing", 100, []int{0, 2, 3}, []int{0, -1, 2, 3}, false},
		{"padding after tail", 100, []int{0}, []int{0}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			a, b := localPeer(ctx, t), localPeer(ctx, t)
			raw, err := webrtc.NewTrackLocalStaticRTP(b.mic.Codec(), b.mic.ID(), b.mic.StreamID())
			if err != nil {
				t.Fatal(err)
			}
			if replaceTrackErr := b.pc.GetSenders()[0].ReplaceTrack(raw); replaceTrackErr != nil {
				t.Fatal(replaceTrackErr)
			}
			connectLocalPeers(ctx, t, a, b)
			e := newStationEpoch(ctx, 1)
			var paddingWorker sync.WaitGroup
			done := make(chan error, 1)
			go func() {
				select {
				case track := <-a.tracks:
					done <- e.output.receive(e.ctx, track)
				case <-ctx.Done():
					done <- ctx.Err()
				}
			}()
			t.Cleanup(func() {
				e.revoke(context.Canceled)
				cancel()
				_ = a.close()
				_ = b.close()
				paddingWorker.Wait()
				<-done
			})
			encoder, err := opus.NewEncoder(16000, 1, opus.AppVoIP)
			if err != nil {
				t.Fatal(err)
			}
			packets := make([][]byte, 4)
			for i := range packets {
				frame := toneFrame(1, i, 440+float64(i)*220)
				buf := make([]byte, 4000)
				n, encodeErr := encoder.Encode(frame.pcm[:], buf)
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				packets[i] = buf[:n]
			}
			for _, i := range tc.arrival {
				if writeRTPErr := raw.WriteRTP(
					&rtp.Packet{
						Version: 2,
						//nolint:gosec // Fixture indices and payload lengths are bounded by the literal test cases.
						SequenceNumber: tc.start + uint16(i),
						//nolint:gosec // Fixture indices and payload lengths are bounded by the literal test cases.
						Timestamp: 1000 + uint32(i)*960,
						Payload:   packets[i],
					},
				); writeRTPErr != nil {
					t.Fatal(writeRTPErr)
				}
			}
			if tc.padding {
				paddingWorker.Go(func() {
					tick := time.NewTicker(10 * time.Millisecond)
					defer tick.Stop()
					for sequence := tc.start + 1; ; sequence++ {
						select {
						case <-ctx.Done():
							return
						case <-tick.C:
						}
						if innerWriteRTPErr := raw.WriteRTP(
							&rtp.Packet{
								Version:        2,
								SequenceNumber: sequence,
								Timestamp:      1960,
								Padding:        true,
								PaddingSize:    1,
							},
						); innerWriteRTPErr != nil {
							if ctx.Err() == nil {
								t.Error(innerWriteRTPErr)
							}
							return
						}
					}
				})
			}
			deadline := time.NewTimer(time.Second)
			defer deadline.Stop()
			decoder, err := opus.NewDecoder(48000, 2)
			if err != nil {
				t.Fatal(err)
			}
			for _, i := range tc.want {
				pcm := make([]int16, samplesPerFrame*2)
				n := samplesPerFrame
				if i < 0 {
					err = decoder.DecodePLC(pcm)
				} else {
					n, err = decoder.Decode(packets[i], pcm)
				}
				if err != nil {
					t.Fatal(err)
				}
				select {
				case got := <-e.output.playback:
					if got.used != n || !slices.Equal(got.pcm[:n*2], pcm[:n*2]) {
						t.Fatal("RTP order or loss concealment corrupted decoded speech")
					}
				case operationErr := <-done:
					done <- operationErr
					t.Fatal("remote receiver ended", operationErr)
				case <-ctx.Done():
					t.Fatal("reorder window did not release the audio tail")
				case <-deadline.C:
					t.Fatal("background RTP postponed the audio playout deadline")
				}
			}
		})
	}
}

func TestRemoteAudioAfterLongPadding(t *testing.T) {
	for _, tc := range []struct {
		name    string
		start   uint16
		padding []int
	}{
		{"half range", 100, []int{33000}},
		{"repeated wraps", 65530, []int{33000, 65535, 98536}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			a, b := localPeer(ctx, t), localPeer(ctx, t)
			raw, err := webrtc.NewTrackLocalStaticRTP(b.mic.Codec(), b.mic.ID(), b.mic.StreamID())
			if err != nil {
				t.Fatal(err)
			}
			if replaceTrackErr := b.pc.GetSenders()[0].ReplaceTrack(raw); replaceTrackErr != nil {
				t.Fatal(replaceTrackErr)
			}
			connectLocalPeers(ctx, t, a, b)
			e := newStationEpoch(ctx, 1)
			done := make(chan error, 1)
			go func() {
				select {
				case track := <-a.tracks:
					done <- e.output.receive(e.ctx, track)
				case <-ctx.Done():
					done <- ctx.Err()
				}
			}()
			t.Cleanup(func() { e.revoke(context.Canceled); cancel(); _ = a.close(); _ = b.close(); <-done })
			encoder, err := opus.NewEncoder(16000, 1, opus.AppVoIP)
			if err != nil {
				t.Fatal(err)
			}
			decoder, err := opus.NewDecoder(48000, 2)
			if err != nil {
				t.Fatal(err)
			}
			packets := make([][]byte, 5)
			for i := range packets {
				frame := toneFrame(1, i, 440+float64(i)*220)
				buf := make([]byte, 4000)
				n, encodeErr := encoder.Encode(frame.pcm[:], buf)
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				packets[i] = buf[:n]
			}
			write := func(sequence uint16, timestamp uint32, payload []byte) {
				t.Helper()
				packet := &rtp.Packet{Version: 2, SequenceNumber: sequence, Timestamp: timestamp, Payload: payload}
				if payload == nil {
					packet.Padding, packet.PaddingSize = true, 1
				}
				if writeRTPErr := raw.WriteRTP(packet); writeRTPErr != nil {
					t.Fatal(writeRTPErr)
				}
			}
			read := func(i int) {
				t.Helper()
				pcm := make([]int16, samplesPerFrame*2)
				if i < 0 {
					err = decoder.DecodePLC(pcm)
				} else {
					_, err = decoder.Decode(packets[i], pcm)
				}
				if err != nil {
					t.Fatal(err)
				}
				select {
				case got := <-e.output.playback:
					if got.used != samplesPerFrame || !slices.Equal(got.pcm[:], pcm) {
						t.Fatal("padding changed Opus history, RTP order, or loss concealment")
					}
				case operationErr := <-done:
					done <- operationErr
					t.Fatal("receiver ended", operationErr)
				case <-time.After(time.Second):
					t.Fatal("valid speech after padding was not decoded")
				}
			}
			sequence, timestamp := tc.start, uint32(1000)
			write(sequence, timestamp, packets[0])
			read(0)
			for _, padding := range tc.padding {
				for i := range padding {
					sequence++
					write(sequence, timestamp+samplesPerFrame, nil)
					if i%50 == 49 {
						time.Sleep(time.Millisecond)
					}
				}
				sequence++
				timestamp += samplesPerFrame
				for _, i := range []int{0, 2, 1, 1, 4} {
					//nolint:gosec // Fixture indices and payload lengths are bounded by the literal test cases.
					write(sequence+uint16(i), timestamp+uint32(i)*samplesPerFrame, packets[i])
				}
				for _, i := range []int{0, 1, 2, -1, 4} {
					read(i)
				}
				write(sequence+3, timestamp+3*samplesPerFrame, packets[3])
				write(sequence+4, timestamp+4*samplesPerFrame, packets[4])
				select {
				case <-e.output.playback:
					t.Fatal("late or duplicate media was played after the reorder deadline")
				case completionErr := <-done:
					done <- completionErr
					t.Fatal("receiver ended", completionErr)
				case <-time.After(2 * reorderDelay):
				}
				sequence += 4
				timestamp += 4 * samplesPerFrame
				t.Logf("speech and decoder history preserved after %d padding packets", padding)
			}
			if innerWriteRTPErr := raw.WriteRTP(
				&rtp.Packet{Version: 2, SequenceNumber: sequence + 1, Timestamp: timestamp + samplesPerFrame},
			); innerWriteRTPErr != nil {
				t.Fatal(innerWriteRTPErr)
			}
			select {
			case terminalErr := <-done:
				done <- terminalErr
				if terminalErr == nil || terminalErr.Error() != "invalid remote Opus packet" {
					t.Fatal("empty non-padding RTP was not rejected", terminalErr)
				}
			case <-ctx.Done():
				t.Fatal("empty non-padding RTP did not end the receiver")
			}
		})
	}
}

func TestRemoteAudioLatePaddingBeforeBufferedSpeech(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a, b := localPeer(ctx, t), localPeer(ctx, t)
	raw, err := webrtc.NewTrackLocalStaticRTP(b.mic.Codec(), b.mic.ID(), b.mic.StreamID())
	if err != nil {
		t.Fatal(err)
	}
	if replaceTrackErr := b.pc.GetSenders()[0].ReplaceTrack(raw); replaceTrackErr != nil {
		t.Fatal(replaceTrackErr)
	}
	connectLocalPeers(ctx, t, a, b)
	e := newStationEpoch(ctx, 1)
	done := make(chan error, 1)
	go func() {
		select {
		case track := <-a.tracks:
			done <- e.output.receive(e.ctx, track)
		case <-ctx.Done():
			done <- ctx.Err()
		}
	}()
	t.Cleanup(func() { e.revoke(context.Canceled); cancel(); _ = a.close(); _ = b.close(); <-done })
	encoder, err := opus.NewEncoder(16000, 1, opus.AppVoIP)
	if err != nil {
		t.Fatal(err)
	}
	packets := make([][]byte, 4)
	for i := range packets {
		frame := toneFrame(1, i, 440)
		data := make([]byte, 4000)
		n, encodeErr := encoder.Encode(frame.pcm[:], data)
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		packets[i] = data[:n]
	}
	write := func(sequence uint16, timestamp uint32, payload []byte) {
		t.Helper()
		packet := &rtp.Packet{Version: 2, SequenceNumber: sequence, Timestamp: timestamp, Payload: payload}
		if payload == nil {
			packet.Padding, packet.PaddingSize = true, 1
		}
		if writeRTPErr := raw.WriteRTP(packet); writeRTPErr != nil {
			t.Fatal(writeRTPErr)
		}
	}
	write(100, 1000, packets[0])
	write(101, 1960, nil)
	write(102, 1960, packets[1])
	write(104, 12520, packets[2])
	write(105, 13480, packets[3])
	write(103, 2920, nil)

	deadline := time.NewTimer(500 * time.Millisecond)
	defer deadline.Stop()
	var blocks []playbackBlock
	for len(blocks) < len(packets) {
		select {
		case block := <-e.output.playback:
			blocks = append(blocks, block)
		case operationErr := <-done:
			done <- operationErr
			t.Fatal("receiver ended", operationErr)
		case <-deadline.C:
			t.Fatalf("decoded %d of 4 valid media packets after reordered padding", len(blocks))
		}
	}
	decoder, err := opus.NewDecoder(48000, 2)
	if err != nil {
		t.Fatal(err)
	}
	for i, block := range blocks {
		if i == 2 {
			decoder, err = opus.NewDecoder(48000, 2)
			if err != nil {
				t.Fatal(err)
			}
		}
		pcm := make([]int16, samplesPerFrame*2)
		n, decodeErr := decoder.Decode(packets[i], pcm)
		if decodeErr != nil {
			t.Fatal(decodeErr)
		}
		if block.used != n || !slices.Equal(block.pcm[:n*2], pcm[:n*2]) {
			t.Fatalf("reordered padding changed decoded PCM for media packet %d", i)
		}
	}
	t.Log("decoded all 4 media packets with exact PCM after reordered padding and timestamp discontinuity")
}
