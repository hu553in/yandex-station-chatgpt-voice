package voice

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/logging"
	"github.com/pion/sctp"
	"github.com/pion/webrtc/v4"
)

const signalingTimeout = 30 * time.Second
const mediaLogInterval = 30 * time.Second

const maxRTCPPacketBytes = 1500

const signalingURL = "https://chatgpt.com/realtime/wm?dcid=0"
const maxAnswerBytes = 1 << 20
const maxSCTPReceiveBufferBytes = 1 << 20

var errRemoteClosed = errors.New("remote voice connection closed")
var errProtocolHangup = errors.New("voice protocol hangup")
var errSetupTimeout = errors.New("voice connection setup timed out")

type peer struct {
	pc        *webrtc.PeerConnection
	dc        *webrtc.DataChannel
	mic       *webrtc.TrackLocalStaticSample
	ctx       context.Context
	cancel    context.CancelCauseFunc
	ready     chan struct{}
	tracks    chan *webrtc.TrackRemote
	trackSeen atomic.Bool
	wg        sync.WaitGroup
	close     func() error
	closing   atomic.Bool
	report    *log.Logger
	failureMu sync.Mutex
	failure   error
	abort     context.CancelCauseFunc

	controlMessages atomic.Uint64
	micRTCPReads    atomic.Uint64
}

//nolint:funlen,gocognit // Callback closures share peer teardown and cancellation state; keep their registration together.
func newPeer(
	ctx context.Context,
	settings webrtc.SettingEngine,
	servers []webrtc.ICEServer,
	report *log.Logger,
	abort context.CancelCauseFunc,
) (*peer, error) {
	settings.SetSCTPMaxMessageSize(maxMessageBytes)
	settings.SetSCTPMaxReceiveBufferSize(maxSCTPReceiveBufferBytes)
	settings.LoggerFactory = &logging.DefaultLoggerFactory{
		Writer:          io.Discard,
		DefaultLogLevel: logging.LogLevelDisabled,
	}
	api := webrtc.NewAPI(webrtc.WithSettingEngine(settings))
	ctx, cancel := context.WithCancelCause(ctx)
	p := &peer{
		report: report,
		ctx:    ctx,
		cancel: cancel,
		ready:  make(chan struct{}),
		tracks: make(chan *webrtc.TrackRemote, 1),
		abort:  abort,
	}
	var err error
	p.pc, err = api.NewPeerConnection(
		webrtc.Configuration{ICEServers: servers, BundlePolicy: webrtc.BundlePolicyMaxBundle},
	)
	if err != nil {
		cancel(err)
		return nil, errors.New("cannot create WebRTC peer")
	}
	p.close = sync.OnceValue(func() error {
		p.closing.Store(true)
		p.cancel(context.Canceled)
		// Peer closure tears down SCTP before joining the DataChannel read loop.
		pcErr := p.pc.GracefulClose()
		p.wg.Wait()
		if pcErr != nil {
			return fmt.Errorf("%w: WebRTC did not close cleanly", errCleanup)
		}
		return nil
	})
	fail := func(message string) (*peer, error) { return nil, errors.Join(errors.New(message), p.close()) }
	p.mic, err = webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   playbackSampleRate,
			Channels:    stereoChannels,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
		},
		"microphone",
		"voice",
	)
	if err != nil {
		return fail("cannot create Opus track")
	}
	tx, err := p.pc.AddTransceiverFromTrack(
		p.mic,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendrecv},
	)
	if err != nil {
		return fail("cannot attach Opus track")
	}
	codecs := tx.Sender().GetParameters().Codecs
	var opusCodecs []webrtc.RTPCodecParameters
	for _, c := range codecs {
		if c.MimeType == webrtc.MimeTypeOpus && c.ClockRate == 48000 && c.Channels == 2 {
			opusCodecs = append(opusCodecs, c)
		}
	}
	if len(opusCodecs) == 0 || tx.SetCodecPreferences(opusCodecs) != nil {
		return fail("cannot select Opus codec")
	}
	p.dc, err = p.pc.CreateDataChannel(
		"",
		&webrtc.DataChannelInit{Negotiated: new(true), Ordered: new(true), ID: new(uint16(0))},
	)
	if err != nil {
		return fail("cannot create voice control channel")
	}
	p.dc.OnOpen(sync.OnceFunc(func() { close(p.ready) }))
	p.dc.OnMessage(func(message webrtc.DataChannelMessage) {
		p.controlMessages.Add(1)
		if !message.IsString {
			p.fail(errors.New("unexpected binary voice control message"))
			return
		}
		p.handleMessage(message.Data)
	})
	p.dc.OnClose(func() { p.cancel(errRemoteClosed) })
	p.dc.OnError(p.channelError)
	var disconnected atomic.Bool
	p.pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		switch state {
		case webrtc.PeerConnectionStateDisconnected:
			disconnected.Store(true)
			p.report.Print("Voice transport disconnected; waiting for native recovery.")
		case webrtc.PeerConnectionStateConnected:
			if disconnected.Swap(false) {
				p.report.Print("Voice transport recovered.")
			}
		case webrtc.PeerConnectionStateFailed:
			p.fail(errors.New("WebRTC connection lost"))
		case webrtc.PeerConnectionStateClosed:
			p.cancel(errRemoteClosed)
		case webrtc.PeerConnectionStateUnknown, webrtc.PeerConnectionStateNew, webrtc.PeerConnectionStateConnecting:
		}
	})
	p.pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if p.ctx.Err() != nil {
			return
		}
		if track.Kind() != webrtc.RTPCodecTypeAudio || !p.trackSeen.CompareAndSwap(false, true) {
			p.cancel(errors.New("unexpected additional remote media track"))
			return
		}
		select {
		case p.tracks <- track:
		case <-p.ctx.Done():
		default:
			p.cancel(errors.New("remote track mailbox overflow"))
		}
	})
	p.wg.Go(func() {
		buffer := make([]byte, maxRTCPPacketBytes)
		for {
			if _, _, readErr := tx.Sender().Read(buffer); readErr != nil {
				if p.ctx.Err() == nil && !closedTransport(readErr) {
					p.fail(errors.New("microphone RTCP transport failed"))
				}
				return
			}
			p.micRTCPReads.Add(1)
		}
	})
	return p, nil
}

func closedTransport(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, context.Canceled)
}

func (p *peer) fail(err error) {
	p.failureMu.Lock()
	if p.failure == nil {
		p.failure = err
	}
	p.failureMu.Unlock()
	if p.abort != nil {
		p.abort(err)
	}
	p.cancel(err)
}

func (p *peer) channelError(err error) {
	// Pion's Stop aborts SCTP; its final stream reset can race association closure.
	if closedTransport(err) || errors.Is(err, sctp.ErrUserInitiatedAbort) ||
		errors.Is(err, sctp.ErrResetPacketInStateNotExist) {
		return
	}
	// SCTP Stop forces a DTLS read deadline to unblock local teardown.
	if p.closing.Load() && errors.Is(err, context.DeadlineExceeded) {
		return
	}
	// Pion can dispatch this before shutdown and run it after OnClose or GracefulClose.
	p.fail(errors.New("voice control channel failed"))
	p.report.Print("Voice control channel failed.")
}

func (p *peer) outcome(result error) error {
	p.failureMu.Lock()
	defer p.failureMu.Unlock()
	//nolint:errorlint // Only the exact sentinel is benign; wrapped or joined failures must remain failures.
	if result == errProtocolHangup {
		result = nil
	}
	if p.failure != nil && !errors.Is(result, p.failure) {
		result = errors.Join(result, p.failure)
	}
	return result
}

func (p *peer) handleMessage(data []byte) {
	//nolint:errorlint // Only the exact sentinel is benign; wrapped or joined failures must remain failures.
	if p.ctx.Err() != nil && context.Cause(p.ctx) != errProtocolHangup {
		return
	}
	ev, err := decodeEvent(data)
	switch {
	case err != nil:
		p.fail(err)
	case ev.err != nil:
		p.fail(ev.err)
	case ev.ended:
		p.cancel(errProtocolHangup)
	}
}

func (p *peer) offer(ctx context.Context) (string, error) {
	if ctx.Err() != nil {
		return "", context.Cause(ctx)
	}
	offer, err := p.pc.CreateOffer(nil)
	if err != nil {
		return "", cmp.Or(context.Cause(ctx), context.Cause(p.ctx), errors.New("cannot create voice offer"))
	}
	gathered := webrtc.GatheringCompletePromise(p.pc)
	if err = p.pc.SetLocalDescription(offer); err != nil {
		return "", cmp.Or(context.Cause(ctx), context.Cause(p.ctx), errors.New("cannot set voice offer"))
	}
	select {
	case <-ctx.Done():
	case <-p.ctx.Done():
	case <-gathered:
	}
	if cause := context.Cause(ctx); cause != nil {
		return "", cause
	}
	if cause := context.Cause(p.ctx); cause != nil {
		return "", cause
	}
	description := p.pc.LocalDescription()
	if description == nil || p.pc.ICEGatheringState() != webrtc.ICEGatheringStateComplete {
		return "", errors.New("ICE offer is incomplete")
	}
	return description.SDP, nil
}

func (p *peer) accept(answer string) error {
	if p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}) != nil {
		return errors.New("ChatGPT SDP answer was not accepted by the native peer")
	}
	return nil
}

//nolint:gochecknoglobals // Offline session tests replace this HTTP-client boundary while exercising fixed-origin requests.
var callClient = signalingClient

func signalingClient() *http.Client {
	defaultTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		panic("default HTTP transport must be *http.Transport")
	}
	transport := defaultTransport.Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	transport.MaxResponseHeaderBytes = maxSessionResponseBytes
	return &http.Client{
		Transport:     transport,
		Timeout:       signalingTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

//nolint:funlen // Keep request validation, response bounds, and sanitized failures together.
func exchangeOffer(
	ctx context.Context,
	client *http.Client,
	auth credential,
	offer string,
	session []byte,
) (string, error) {
	if !validCredential(auth) {
		return "", errors.New("invalid web credential")
	}
	if len(offer) > maxAnswerBytes || !strings.HasPrefix(offer, "v=0") {
		return "", errors.New("invalid local SDP offer")
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("sdp", offer); err != nil {
		return "", errors.New("cannot encode offer")
	}
	if err := form.WriteField("session", string(session)); err != nil {
		return "", errors.New("cannot encode voice session")
	}
	if form.Close() != nil {
		return "", errors.New("cannot finish offer")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, signalingURL, &body)
	if err != nil {
		return "", errors.New("cannot prepare signaling request")
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Origin", "https://chatgpt.com")
	req.Header.Set("Referer", "https://chatgpt.com/")
	req.Header.Set("User-Agent", "yandex-station-chatgpt-voice/0.1")
	req.Header.Set("Oai-Device-Id", auth.DeviceID)
	req.Header.Set("Oai-Language", "en-US")
	req.Header.Set("Oai-Client-Version", "prod-fb4a8a2a751dfec391053cfd7b01c52699ccf78c")
	req.Header.Set("Oai-Client-Build-Number", "8370486")
	req.Header.Set("Authorization", "Bearer "+auth.AccessToken)
	safeClient := *client
	safeClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := safeClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", context.Cause(ctx)
		}
		return "", errors.New("voice signaling HTTPS request failed; check network, TLS, and service availability")
	}
	defer response.Body.Close()
	if response.Header.Get("Cf-Mitigated") == "challenge" {
		return "", fmt.Errorf(
			"ChatGPT Voice request received a Cloudflare challenge (HTTP %d); check the Station's network",
			response.StatusCode,
		)
	}
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return "", errors.New("ChatGPT rejected the web session (401); run make login on the computer")
	case http.StatusForbidden:
		return "", errors.New(
			"ChatGPT voice signaling returned HTTP 403; check browser Voice access on the Station's network",
		)
	case http.StatusOK, http.StatusCreated:
	default:
		return "", fmt.Errorf("ChatGPT voice signaling returned HTTP %d", response.StatusCode)
	}
	answer, err := io.ReadAll(io.LimitReader(response.Body, maxAnswerBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return "", context.Cause(ctx)
		}
		return "", errors.New("cannot read voice SDP answer")
	}
	if len(answer) > maxAnswerBytes {
		return "", errors.New("voice SDP answer exceeds 1 MiB")
	}
	sdp := strings.TrimSpace(string(answer))
	if !strings.HasPrefix(sdp, "v=0\r\n") && !strings.HasPrefix(sdp, "v=0\n") {
		return "", errors.New("ChatGPT did not return an SDP answer")
	}
	return sdp + "\r\n", nil
}

//nolint:cyclop,errorlint,funlen,gocognit,gocyclo // Keep ordered media teardown and exact sentinel identity; aggregates remain failures.
func runCall(e *stationEpoch, sessionFile string, capture *stationCapture, settings sessionSettings) (result error) {
	defer func() {
		switch result {
		case nil, errAlicePriority, context.Canceled:
			return
		case context.DeadlineExceeded:
			if e.ctx.Err() == context.DeadlineExceeded {
				return
			}
		}
		if !errors.Is(result, errStationAudio) {
			result = voiceCallError{result}
		}
	}()
	if !e.allowed() {
		return context.Cause(e.ctx)
	}
	if settings.Mini1SessionLight && e.output.cuePlayer == mini1CuePlayer {
		lightCtx, stopLight := context.WithCancel(e.ctx)
		var light sync.WaitGroup
		light.Go(func() { showSessionLight(lightCtx, e.report) })
		defer func() { stopLight(); light.Wait() }()
	}
	client := callClient()
	defer client.CloseIdleConnections()
	renewCtx, stopRenew := context.WithTimeoutCause(e.ctx, renewTimeout, errRenewTimeout)
	auth, err := sessionForCall(renewCtx, sessionFile, client, e.report)
	stopRenew()
	if err != nil {
		return err
	}
	ctx := e.ctx
	var workers sync.WaitGroup
	p, err := newPeer(
		ctx,
		webrtc.SettingEngine{},
		[]webrtc.ICEServer{{URLs: []string{"stun:stun.l.google.com:19302", "stun:stun4.l.google.com:19302"}}},
		e.report,
		e.revoke,
	)
	if err != nil {
		return err
	}
	ctx = p.ctx
	playbackOpened := false
	complete := func(cause error) error {
		if cause != errProtocolHangup {
			return cause
		}
		capture.beginDraining()
		workers.Wait()
		if p.close() != nil || p.outcome(cause) != nil {
			return cause
		}
		if playbackOpened {
			e.report.Print("Voice call ended by ChatGPT; finishing received audio.")
			if finishErr := e.output.finish(e.ctx); finishErr != nil {
				return finishErr
			}
		}
		return errProtocolHangup
	}
	shutdown := sync.OnceValue(func() error {
		e.revoke(context.Canceled)
		return errors.Join(e.output.close(), p.close())
	})
	setupStage := "ice-gathering"
	var mediaReadyAt time.Time
	defer func() {
		cleanupErr := shutdown()
		workers.Wait()
		result = p.outcome(result)
		if cleanupErr != nil {
			result = errors.Join(result, cleanupErr)
		}
		if errors.Is(result, errSetupTimeout) {
			result = fmt.Errorf("%w (stage=%s)", result, setupStage)
		}
		if !mediaReadyAt.IsZero() {
			logMediaProgress(p, capture, mediaReadyAt, "final")
		}
	}()
	stopPeerCancel := context.AfterFunc(p.ctx, func() {
		if cause := context.Cause(p.ctx); cause != errProtocolHangup {
			e.revoke(cause)
		}
	})
	defer stopPeerCancel()
	setupStarted := time.Now()
	setupCtx, finishSetup := context.WithTimeoutCause(ctx, setupTimeout, errSetupTimeout)
	defer finishSetup()
	stopSetupTimeout := context.AfterFunc(setupCtx, func() {
		if errors.Is(context.Cause(setupCtx), errSetupTimeout) {
			e.revoke(errSetupTimeout)
		}
	})
	defer stopSetupTimeout()
	offer, err := p.offer(setupCtx)
	if err != nil {
		return complete(err)
	}
	session, err := encodeSession(time.Now(), settings)
	if err != nil {
		return errors.New("cannot encode voice session")
	}
	setupStage = "https-signaling"
	answer, err := exchangeOffer(setupCtx, client, auth, offer, session)
	if err != nil {
		return complete(err)
	}
	if cause := context.Cause(setupCtx); cause != nil {
		return complete(cause)
	}
	setupStage = "apply-remote-answer"
	if err = p.accept(answer); err != nil {
		return err
	}
	if cause := context.Cause(setupCtx); cause != nil {
		return complete(cause)
	}
	// Closing Pion during SDP application can remove the ICE agent it is still using.
	stopShutdown := context.AfterFunc(e.ctx, func() { _ = shutdown() })
	defer stopShutdown()
	setupStage = "webrtc-control-channel"
	select {
	case <-setupCtx.Done():
	case <-p.ready:
	}
	if cause := context.Cause(setupCtx); cause != nil {
		return complete(cause)
	}
	setupStage = "alsa-playback"
	if err = e.output.open(); err != nil {
		return err
	}
	playbackOpened = true
	if cause := context.Cause(setupCtx); cause != nil {
		return complete(cause)
	}
	setupStage = "ready-cue"
	e.readyPlayerStarted, err = e.output.playReadyCue(setupCtx)
	if err != nil {
		return complete(err)
	}
	finishSetup()
	if cause := context.Cause(setupCtx); cause != context.Canceled {
		return complete(cause)
	}
	if err = capture.beginStreaming(ctx); err != nil {
		return complete(err)
	}
	mediaReadyAt = time.Now()
	e.report.Printf("Voice media ready. Setup took %s.", mediaReadyAt.Sub(setupStarted).Round(time.Millisecond))
	workers.Go(func() {
		if sendErr := e.output.send(ctx, p.mic, capture.input); sendErr != nil {
			e.revoke(sendErr)
		}
	})
	ticker := time.NewTicker(mediaLogInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return complete(context.Cause(ctx))
		case <-ticker.C:
			logMediaProgress(p, capture, mediaReadyAt, "progress")
		case track := <-p.tracks:
			workers.Go(func() {
				if receiveErr := e.output.receive(ctx, track); receiveErr != nil {
					e.revoke(receiveErr)
				}
			})
		}
	}
}

func logMediaProgress(p *peer, capture *stationCapture, started time.Time, phase string) {
	a := capture.epoch.output
	writes := a.media.micWrites.Load()
	encoded := a.media.micEncoded.Load()
	enqueued, queued := capture.microphoneProgress()
	decoded := a.media.remoteDecoded.Load()
	p.report.Printf(
		"Voice media %s: elapsed=%s mic_enqueued=%d mic_encoded=%d mic_writes=%d mic_queue=%d "+
			"mic_rtcp_reads=%d control_messages=%d remote_rtp=%d remote_decoded=%d playback_pcm_frames=%d playback_drops=%d",
		phase, time.Since(started).Round(time.Second), enqueued, encoded, writes, queued,
		p.micRTCPReads.Load(), p.controlMessages.Load(), a.media.remoteRTP.Load(), decoded,
		a.media.playbackFrames.Load(), a.playbackDrops.Load(),
	)
}
