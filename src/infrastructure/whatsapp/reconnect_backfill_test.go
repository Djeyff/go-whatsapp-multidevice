package whatsapp

import (
	"context"
	"testing"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"go.mau.fi/whatsmeow"
)

func TestReconnectBackfillTrackerThresholdsAndCooldown(t *testing.T) {
	now := time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)
	tr := newReconnectBackfillTracker()
	tr.nowFn = func() time.Time { return now }

	// Short 5m disconnect must NOT trigger history sync
	tr.RecordDisconnect("dev-1")
	now = now.Add(5 * time.Minute)
	if ok, _, _ := tr.EvaluateReconnect("dev-1"); ok {
		t.Fatal("5m gap must not trigger reconnect backfill")
	}

	// 9.5h outage gap MUST trigger 1-day history sync
	tr.RecordDisconnect("dev-1")
	now = now.Add(9*time.Hour + 30*time.Minute)
	ok, gap, days := tr.EvaluateReconnect("dev-1")
	if !ok || days != 1 || gap < 9*time.Hour {
		t.Fatalf("expected sync=true days=1 for 9.5h gap, got ok=%v gap=%v days=%d", ok, gap, days)
	}

	// Second outage inside 30m cooldown must be suppressed
	tr.RecordDisconnect("dev-1")
	now = now.Add(20 * time.Minute)
	if ok2, _, _ := tr.EvaluateReconnect("dev-1"); ok2 {
		t.Fatal("second reconnect within 30m cooldown must be suppressed")
	}

	// Multi-day outage (5 days) caps at maxReconnectBackfillDays (3)
	now = now.Add(35 * time.Minute)
	tr.RecordDisconnect("dev-1")
	now = now.Add(5 * 24 * time.Hour)
	ok3, _, days3 := tr.EvaluateReconnect("dev-1")
	if !ok3 || days3 != maxReconnectBackfillDays {
		t.Fatalf("expected capped days=%d, got ok=%v days=%d", maxReconnectBackfillDays, ok3, days3)
	}
}

func TestPairingSessionPhoneCodeProtectsAgainstQRLifetimeExpiry(t *testing.T) {
	session := NewPairingSession(context.Background(), "phone-code-session-1")
	events := make(chan whatsmeow.QRChannelItem, 2)
	disconnected := false
	done := make(chan struct{})

	go func() {
		defer close(done)
		ConsumePairingQRChannel(session, events, PairingQRConsumer{
			MaxLifetime: 40 * time.Millisecond,
			OnLifetimeExpired: func() {
				disconnected = true
			},
			WriteImage: func(code string) (string, error) {
				return "qr-" + code + ".png", nil
			},
		})
	}()

	events <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: "qr1", Timeout: time.Minute}
	if err := session.WaitReady(context.Background()); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	session.MarkPhoneCodeIssued()

	// Wait past MaxLifetime; phone-code session must stay alive and not disconnect.
	time.Sleep(70 * time.Millisecond)
	if disconnected {
		t.Fatal("OnLifetimeExpired disconnected an active phone-code pairing session")
	}
	if session.IsTerminal() {
		t.Fatalf("phone-code session should still be active, got state=%s", session.Snapshot().State)
	}

	events <- whatsmeow.QRChannelSuccess
	<-done
	if session.Snapshot().State != PairingSessionPaired {
		t.Fatalf("expected paired state, got %s", session.Snapshot().State)
	}
}

func TestShouldAutoConnectAllowsUnregisteredWhenIdentityServiceConfirmsConnected(t *testing.T) {
	prevURL := config.RetenaAutoConnectIdentityURL
	config.RetenaAutoConnectIdentityURL = "https://identity.internal/wa/{jid}"
	t.Cleanup(func() { config.RetenaAutoConnectIdentityURL = prevURL })

	withAutoConnectSeams(t,
		func(string) (*domainChatStorage.DeviceRecord, error) { return nil, nil },
		func(context.Context, string) (bool, error) { return true, nil },
	)

	verdict := ShouldAutoConnect(context.Background(), "18498837876@s.whatsapp.net", "")
	if !verdict.Allow {
		t.Fatalf("expected Allow=true when tenant identity confirms connected, got %+v", verdict)
	}
}
