package whatsapp

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
)

type PairingQRConsumer struct {
	WriteImage        func(code string) (string, error)
	RemoveImageAfter  func(path string, after time.Duration)
	Now               func() time.Time
	MaxLifetime       time.Duration
	OnLifetimeExpired func()
}

func ConsumePairingQRChannel(session *PairingSession, events <-chan whatsmeow.QRChannelItem, consumer PairingQRConsumer) {
	if session == nil {
		return
	}
	now := consumer.Now
	if now == nil {
		now = time.Now
	}

	var lifetimeTimer *time.Timer
	var lifetimeExpired <-chan time.Time
	var lifetimeDeadline time.Time
	if consumer.MaxLifetime > 0 {
		lifetimeDeadline = now().Add(consumer.MaxLifetime)
		lifetimeTimer = time.NewTimer(consumer.MaxLifetime)
		lifetimeExpired = lifetimeTimer.C
		defer lifetimeTimer.Stop()
	}

	for {
		var event whatsmeow.QRChannelItem
		var ok bool
		select {
		case <-lifetimeExpired:
			if expirePairingSession(session, consumer, now()) {
				return
			}
			lifetimeExpired = nil
			lifetimeDeadline = time.Time{}
			continue
		case <-session.Context().Done():
			return
		case event, ok = <-events:
			if !ok {
				if !session.IsTerminal() {
					session.MarkTerminal(PairingSessionFailed, "qr_channel_closed", now())
				}
				return
			}
		}
		eventAt := now()
		if !lifetimeDeadline.IsZero() && !eventAt.Before(lifetimeDeadline) {
			if expirePairingSession(session, consumer, eventAt) {
				return
			}
			lifetimeExpired = nil
			lifetimeDeadline = time.Time{}
		}

		switch event.Event {
		case whatsmeow.QRChannelEventCode:
			if consumer.WriteImage == nil {
				session.MarkTerminal(PairingSessionFailed, "qr_image_writer_missing", now())
				return
			}
			imagePath, err := consumer.WriteImage(event.Code)
			if err != nil {
				session.MarkTerminal(PairingSessionFailed, "qr_image_write_failed", now())
				return
			}
			session.PublishQR(imagePath, eventAt, event.Timeout)
			if consumer.RemoveImageAfter != nil {
				consumer.RemoveImageAfter(imagePath, event.Timeout)
			}
		case whatsmeow.QRChannelSuccess.Event:
			session.MarkTerminal(PairingSessionPaired, "", now())
			return
		case whatsmeow.QRChannelTimeout.Event:
			// Pending and issued phone codes have their own completion path and deadline.
			session.tryExpireQR(now())
			return
		case whatsmeow.QRChannelClientOutdated.Event:
			session.MarkTerminal(PairingSessionFailed, "client_outdated", now())
			return
		case whatsmeow.QRChannelScannedWithoutMultidevice.Event:
			session.MarkTerminal(PairingSessionFailed, "multidevice_required", now())
			return
		case whatsmeow.QRChannelErrUnexpectedEvent.Event:
			session.MarkTerminal(PairingSessionFailed, "unexpected_pairing_state", now())
			return
		case whatsmeow.QRChannelEventError:
			session.MarkTerminal(PairingSessionFailed, "pairing_error", now())
			return
		case whatsmeow.QRChannelEventPasskeyRequest, whatsmeow.QRChannelEventPasskeyResponse:
			// The device event handler owns passkey state; the QR session stays active.
		default:
			session.MarkTerminal(PairingSessionFailed, "unknown_pairing_event", now())
			return
		}
	}
}

func expirePairingSession(session *PairingSession, consumer PairingQRConsumer, terminalAt time.Time) bool {
	transitioned := session.tryExpireQR(terminalAt)
	if transitioned && consumer.OnLifetimeExpired != nil {
		consumer.OnLifetimeExpired()
	}
	return transitioned
}

type PairingSessionState string

const (
	PairingSessionStarting PairingSessionState = "starting"
	PairingSessionQRReady  PairingSessionState = "qr_ready"
	PairingSessionPaired   PairingSessionState = "paired"
	PairingSessionExpired  PairingSessionState = "expired"
	PairingSessionFailed   PairingSessionState = "failed"
	PairingSessionCanceled PairingSessionState = "canceled"
)

type PairingSessionSnapshot struct {
	SessionID  string
	Generation int64
	ImagePath  string
	EmittedAt  time.Time
	ValidUntil time.Time
	State      PairingSessionState
	ErrorCode  string
	TerminalAt time.Time
}

type PairingSession struct {
	mu                   sync.RWMutex
	id                   string
	ctx                  context.Context
	cancel               context.CancelFunc
	ready                chan struct{}
	readyOnce            sync.Once
	generation           int64
	imagePath            string
	emittedAt            time.Time
	validUntil           time.Time
	state                PairingSessionState
	errorCode            string
	terminalAt           time.Time
	phonePairingInFlight bool
	phoneCodeTimer       *time.Timer
}

func (s *PairingSession) MarkPhoneCodeIssued() {
	s.markPhoneCodeIssued(180 * time.Second)
}

func (s *PairingSession) markPhoneCodeIssued(ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if isTerminalPairingSessionState(s.state) {
		return
	}
	if s.phoneCodeTimer != nil {
		s.phoneCodeTimer.Stop()
	}
	// The QR consumer can exit before PairPhone returns. Bound the phone
	// window independently, starting when the provider issues the code.
	var timer *time.Timer
	timer = time.AfterFunc(ttl, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.phoneCodeTimer == timer {
			s.markTerminalLocked(PairingSessionExpired, "phone_code_window_expired", time.Now())
		}
	})
	s.phoneCodeTimer = timer
}

func (s *PairingSession) IsPhoneCodeIssued() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.phoneCodeTimer != nil
}

func (s *PairingSession) BeginPhonePairing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phonePairingInFlight || isTerminalPairingSessionState(s.state) {
		return false
	}
	if s.phoneCodeTimer != nil {
		s.phoneCodeTimer.Stop()
		s.phoneCodeTimer = nil
	}
	s.phonePairingInFlight = true
	return true
}

func (s *PairingSession) EndPhonePairing() {
	s.mu.Lock()
	s.phonePairingInFlight = false
	s.mu.Unlock()
}

func NewPairingSession(parent context.Context, id string) *PairingSession {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	return &PairingSession{
		id:     id,
		ctx:    ctx,
		cancel: cancel,
		ready:  make(chan struct{}),
		state:  PairingSessionStarting,
	}
}

func (s *PairingSession) ID() string {
	return s.id
}

func (s *PairingSession) Context() context.Context {
	return s.ctx
}

func (s *PairingSession) PublishQR(imagePath string, emittedAt time.Time, timeout time.Duration) PairingSessionSnapshot {
	s.mu.Lock()
	if !isTerminalPairingSessionState(s.state) {
		s.generation++
		s.imagePath = imagePath
		s.emittedAt = emittedAt
		s.validUntil = emittedAt.Add(timeout)
		s.state = PairingSessionQRReady
		s.errorCode = ""
	}
	snapshot := s.snapshotLocked()
	s.mu.Unlock()

	if snapshot.Generation > 0 {
		s.readyOnce.Do(func() { close(s.ready) })
	}
	return snapshot
}

func (s *PairingSession) WaitReady(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-s.ready:
		return pairingSessionReadiness(s.Snapshot())
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return pairingSessionReadiness(s.Snapshot())
	}
}

func pairingSessionReadiness(snapshot PairingSessionSnapshot) error {
	if isTerminalPairingSessionState(snapshot.State) {
		if snapshot.ErrorCode != "" {
			return fmt.Errorf("pairing session %s: %s", snapshot.State, snapshot.ErrorCode)
		}
		return fmt.Errorf("pairing session %s before QR readiness", snapshot.State)
	}
	if snapshot.Generation > 0 {
		return nil
	}
	return fmt.Errorf("pairing session %s before QR readiness", snapshot.State)
}

func (s *PairingSession) MarkTerminal(state PairingSessionState, errorCode string, terminalAt time.Time) PairingSessionSnapshot {
	snapshot, _ := s.TryMarkTerminal(state, errorCode, terminalAt)
	return snapshot
}

func (s *PairingSession) TryMarkTerminal(state PairingSessionState, errorCode string, terminalAt time.Time) (PairingSessionSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.markTerminalLocked(state, errorCode, terminalAt)
}

// Check the intent and expire under the same lock as BeginPhonePairing.
func (s *PairingSession) tryExpireQR(at time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phonePairingInFlight || s.phoneCodeTimer != nil {
		return false
	}
	_, transitioned := s.markTerminalLocked(PairingSessionExpired, "qr_window_expired", at)
	return transitioned
}

func (s *PairingSession) markTerminalLocked(state PairingSessionState, errorCode string, terminalAt time.Time) (PairingSessionSnapshot, bool) {
	if !isTerminalPairingSessionState(state) {
		state = PairingSessionFailed
		if errorCode == "" {
			errorCode = "invalid_terminal_state"
		}
	}

	transitioned := false
	if !isTerminalPairingSessionState(s.state) {
		s.state = state
		s.errorCode = errorCode
		s.terminalAt = terminalAt
		if s.phoneCodeTimer != nil {
			s.phoneCodeTimer.Stop()
			s.phoneCodeTimer = nil
		}
		transitioned = true
	}
	snapshot := s.snapshotLocked()

	s.readyOnce.Do(func() { close(s.ready) })
	s.cancel()
	return snapshot, transitioned
}

func (s *PairingSession) Snapshot() PairingSessionSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshotLocked()
}

func (s *PairingSession) IsTerminal() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return isTerminalPairingSessionState(s.state)
}

func (s *PairingSession) CanReplace() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch s.state {
	case PairingSessionPaired, PairingSessionExpired, PairingSessionFailed, PairingSessionCanceled:
		return true
	default:
		return false
	}
}

func (s *PairingSession) snapshotLocked() PairingSessionSnapshot {
	return PairingSessionSnapshot{
		SessionID:  s.id,
		Generation: s.generation,
		ImagePath:  s.imagePath,
		EmittedAt:  s.emittedAt,
		ValidUntil: s.validUntil,
		State:      s.state,
		ErrorCode:  s.errorCode,
		TerminalAt: s.terminalAt,
	}
}

func isTerminalPairingSessionState(state PairingSessionState) bool {
	switch state {
	case PairingSessionPaired, PairingSessionExpired, PairingSessionFailed, PairingSessionCanceled:
		return true
	default:
		return false
	}
}
