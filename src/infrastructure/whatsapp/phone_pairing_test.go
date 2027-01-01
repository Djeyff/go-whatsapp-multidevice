package whatsapp

import (
	"context"
	"testing"
	"time"

	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types/events"
)

func TestPhoneLoginReplacesTerminalAndDisconnectedSessions(t *testing.T) {
	for _, state := range []PairingSessionState{PairingSessionExpired, PairingSessionFailed, PairingSessionCanceled, PairingSessionPaired, PairingSessionQRReady} {
		t.Run(string(state), func(t *testing.T) {
			instance := NewDeviceInstance("device", whatsmeow.NewClient(&store.Device{}, nil), nil)
			old, _ := instance.GetOrCreatePairingSession(func() *PairingSession {
				return NewPairingSession(t.Context(), "old")
			})
			if state == PairingSessionQRReady {
				old.PublishQR("qr", time.Now(), time.Minute)
			} else {
				old.MarkTerminal(state, "", time.Now())
			}
			fresh, created := instance.GetOrCreatePhonePairingSession(func() *PairingSession {
				return NewPairingSession(t.Context(), "fresh")
			})
			if !created || fresh == old || fresh != instance.PairingSession() || fresh.IsTerminal() || old.Context().Err() == nil {
				t.Fatal("phone login did not retire the old session and start a fresh one")
			}
		})
	}
}

func TestPhoneCodeExpiresAfterQRTimeout(t *testing.T) {
	for _, pending := range []bool{false, true} {
		session := NewPairingSession(t.Context(), "phone")
		session.PublishQR("qr", time.Now(), time.Minute)
		if pending {
			session.BeginPhonePairing()
		} else {
			session.markPhoneCodeIssued(50 * time.Millisecond)
		}
		qr := make(chan whatsmeow.QRChannelItem, 1)
		qr <- whatsmeow.QRChannelTimeout
		ConsumePairingQRChannel(session, qr, PairingQRConsumer{})
		if session.IsTerminal() {
			t.Fatalf("QR timeout ended phone pairing (pending=%t)", pending)
		}
		if pending {
			session.markPhoneCodeIssued(time.Millisecond)
			session.EndPhonePairing()
		}
		select {
		case <-session.Context().Done():
		case <-time.After(time.Second):
			t.Fatal("phone session outlived its deadline")
		}
		if snap := session.Snapshot(); snap.State != PairingSessionExpired || snap.ErrorCode != "phone_code_window_expired" {
			t.Fatalf("unexpected phone expiry: %+v", snap)
		}
	}
}

func TestPhonePairingSurvivesQRDeadlineAndStopsTimerOnSuccess(t *testing.T) {
	session := NewPairingSession(t.Context(), "phone")
	session.PublishQR("qr", time.Now(), time.Minute)
	session.BeginPhonePairing()
	qr := make(chan whatsmeow.QRChannelItem, 1)
	qr <- whatsmeow.QRChannelTimeout
	clock := time.Now()
	ConsumePairingQRChannel(session, qr, PairingQRConsumer{
		MaxLifetime:       time.Minute,
		Now:               func() time.Time { clock = clock.Add(time.Minute); return clock },
		OnLifetimeExpired: func() { t.Fatal("QR deadline disconnected phone pairing") },
	})
	session.MarkPhoneCodeIssued()
	session.EndPhonePairing()
	if !session.IsPhoneCodeIssued() {
		t.Fatal("phone code was not issued")
	}
	session.MarkTerminal(PairingSessionPaired, "", time.Now())
	if session.IsPhoneCodeIssued() || session.Snapshot().State != PairingSessionPaired {
		t.Fatal("successful session retained its phone expiry timer")
	}
}

func TestPairingFailureIsDeviceScoped(t *testing.T) {
	for _, event := range []any{&events.StreamReplaced{}, &events.Disconnected{}, &events.ConnectFailure{}, &events.PairError{}} {
		instance := NewDeviceInstance("first", whatsmeow.NewClient(&store.Device{}, nil), nil)
		instance.SetState(domainDevice.DeviceStateConnected)
		other := NewDeviceInstance("other", nil, nil)
		for _, d := range []*DeviceInstance{instance, other} {
			d.GetOrCreatePairingSession(func() *PairingSession { return NewPairingSession(t.Context(), d.ID()) })
		}
		handler(context.Background(), instance, event)
		if instance.PairingSession().Snapshot().State != PairingSessionFailed || other.PairingSession().IsTerminal() {
			t.Fatalf("%T did not fail only the affected session", event)
		}
		if _, replaced := event.(*events.StreamReplaced); replaced && instance.State() != domainDevice.DeviceStateDisconnected {
			t.Fatal("replaced stream still appears connected")
		}
	}
}

func TestPhoneLoginReusesStartingSessionInsteadOfCanceling(t *testing.T) {
	instance := NewDeviceInstance("device", whatsmeow.NewClient(&store.Device{}, nil), nil)
	starting, created := instance.GetOrCreatePhonePairingSession(func() *PairingSession {
		return NewPairingSession(t.Context(), "starting")
	})
	if !created || starting.Snapshot().State != PairingSessionStarting {
		t.Fatalf("expected new starting session, got created=%t state=%s", created, starting.Snapshot().State)
	}
	reused, createdAgain := instance.GetOrCreatePhonePairingSession(func() *PairingSession {
		return NewPairingSession(t.Context(), "replacement")
	})
	if createdAgain || reused != starting || starting.Context().Err() != nil {
		t.Fatalf("concurrent phone login canceled in-flight starting session: createdAgain=%t same=%t err=%v", createdAgain, reused == starting, starting.Context().Err())
	}
}
