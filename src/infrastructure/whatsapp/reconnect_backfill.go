package whatsapp

import (
	"context"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"google.golang.org/protobuf/proto"
)

const (
	defaultReconnectBackfillMinGap   = 15 * time.Minute
	defaultReconnectBackfillCooldown = 30 * time.Minute
	maxReconnectBackfillDays         = 3
)

type reconnectBackfillTracker struct {
	mu               sync.Mutex
	disconnectedAt   map[string]time.Time
	lastRequestedAt  map[string]time.Time
	minGap           time.Duration
	cooldown         time.Duration
	nowFn            func() time.Time
}

func newReconnectBackfillTracker() *reconnectBackfillTracker {
	minGap := defaultReconnectBackfillMinGap
	if raw := strings.TrimSpace(os.Getenv("RETENA_RECONNECT_BACKFILL_MIN_GAP_MINUTES")); raw != "" {
		if mins, err := strconv.Atoi(raw); err == nil && mins > 0 {
			minGap = time.Duration(mins) * time.Minute
		}
	}
	return &reconnectBackfillTracker{
		disconnectedAt:  make(map[string]time.Time),
		lastRequestedAt: make(map[string]time.Time),
		minGap:          minGap,
		cooldown:        defaultReconnectBackfillCooldown,
		nowFn:           time.Now,
	}
}

var (
	defaultReconnectBackfill = newReconnectBackfillTracker()
	sendReconnectHistorySyncFn = defaultSendReconnectHistorySync
)

func (t *reconnectBackfillTracker) RecordDisconnect(deviceID string) {
	id := strings.TrimSpace(deviceID)
	if id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := t.disconnectedAt[id]; !exists {
		t.disconnectedAt[id] = t.nowFn().UTC()
	}
}

// EvaluateReconnect checks whether a device reconnected after a gap exceeding minGap.
// Returns (shouldSync, gap, days). Clears the recorded disconnect timestamp.
func (t *reconnectBackfillTracker) EvaluateReconnect(deviceID string) (bool, time.Duration, int) {
	id := strings.TrimSpace(deviceID)
	if id == "" {
		return false, 0, 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	discAt, ok := t.disconnectedAt[id]
	if !ok {
		return false, 0, 0
	}
	delete(t.disconnectedAt, id)

	now := t.nowFn().UTC()
	gap := now.Sub(discAt)
	if gap < t.minGap {
		return false, gap, 0
	}
	if lastReq, seen := t.lastRequestedAt[id]; seen && now.Sub(lastReq) < t.cooldown {
		return false, gap, 0
	}
	t.lastRequestedAt[id] = now

	days := int(math.Ceil(gap.Hours() / 24.0))
	if days < 1 {
		days = 1
	}
	if days > maxReconnectBackfillDays {
		days = maxReconnectBackfillDays
	}
	return true, gap, days
}

func defaultSendReconnectHistorySync(ctx context.Context, client *whatsmeow.Client, days int) (string, error) {
	if client == nil || client.Store == nil || client.Store.ID == nil || !client.IsLoggedIn() || !client.IsConnected() {
		return "", nil
	}
	now := time.Now().UTC()
	from := now.Add(-time.Duration(days) * 24 * time.Hour).Unix()
	requestID := uuid.NewString()
	message := &waE2E.Message{
		ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE.Enum(),
			PeerDataOperationRequestMessage: &waE2E.PeerDataOperationRequestMessage{
				PeerDataOperationRequestType: waE2E.PeerDataOperationRequestType_FULL_HISTORY_SYNC_ON_DEMAND.Enum(),
				FullHistorySyncOnDemandRequest: &waE2E.PeerDataOperationRequestMessage_FullHistorySyncOnDemandRequest{
					RequestMetadata: &waE2E.FullHistorySyncOnDemandRequestMetadata{
						RequestID:       proto.String(requestID),
						BusinessProduct: proto.String("retena"),
					},
					HistorySyncConfig: store.DeviceProps.HistorySyncConfig,
					FullHistorySyncOnDemandConfig: &waE2E.FullHistorySyncOnDemandConfig{
						HistoryFromTimestamp: proto.Uint64(uint64(from)),
						HistoryDurationDays:  proto.Uint32(uint32(days)),
					},
				},
			},
		},
	}
	_, err := client.SendPeerMessage(ctx, message)
	if err != nil {
		return "", err
	}
	return requestID, nil
}

// MaybeTriggerReconnectBackfill requests on-demand history sync after a >15m disconnect gap.
func MaybeTriggerReconnectBackfill(ctx context.Context, client *whatsmeow.Client, instance *DeviceInstance) {
	if instance == nil || client == nil {
		return
	}
	deviceID := strings.TrimSpace(instance.ID())
	shouldSync, gap, days := defaultReconnectBackfill.EvaluateReconnect(deviceID)
	if !shouldSync {
		return
	}
	go func() {
		reqCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		reqID, err := sendReconnectHistorySyncFn(reqCtx, client, days)
		if err != nil {
			logrus.WithFields(logrus.Fields{
				"event":       "reconnect_backfill",
				"outcome":     "request_failed",
				"device_ref":  safeLogRef("device", deviceID),
				"gap_seconds": int(gap.Seconds()),
				"days":        days,
				"error_class": safeErrorClass(err),
			}).Warn("[RECONNECT_BACKFILL] automatic history sync request failed")
			return
		}
		if reqID != "" {
			logrus.WithFields(logrus.Fields{
				"event":       "reconnect_backfill",
				"outcome":     "requested",
				"device_ref":  safeLogRef("device", deviceID),
				"gap_seconds": int(gap.Seconds()),
				"days":        days,
				"request_id":  reqID,
			}).Info("[RECONNECT_BACKFILL] requested automatic post-reconnect history sync")
		}
	}()
}
