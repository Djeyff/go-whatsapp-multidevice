package usecase

import (
	"testing"

	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
)

func TestLoggedOutDeviceStatusAndRemoval(t *testing.T) {
	manager := whatsapp.NewDeviceManager(nil, nil, nil)
	service := NewDeviceService(manager)
	for _, client := range []*whatsmeow.Client{nil, whatsmeow.NewClient(&store.Device{}, nil)} {
		inst := whatsapp.NewDeviceInstance("device", client, nil)
		inst.SetState(domainDevice.DeviceStateLoggedOut)
		manager.AddDevice(inst)
		connected, loggedIn, err := service.GetStatus(t.Context(), inst.ID())
		if err != nil || connected || loggedIn {
			t.Fatalf("logged-out status: connected=%t loggedIn=%t err=%v", connected, loggedIn, err)
		}
		session, _ := inst.GetOrCreatePairingSession(newPairingSession)
		if err := service.RemoveDevice(t.Context(), inst.ID()); err != nil {
			t.Fatal(err)
		}
		if _, ok := manager.GetDevice(inst.ID()); ok || inst.GetClient() != nil || session.Context().Err() == nil {
			t.Fatal("removed device retained its registry entry, client or pairing session")
		}
	}
}
