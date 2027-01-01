package chatstorage

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/sqlite"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestCreateMessageRevokeWithoutDevicePreservesStoredMessage(t *testing.T) {
	repo := NewStorageRepository(openTestDB(t)).(*SQLiteRepository)
	require.NoError(t, repo.InitializeSchema())
	ctx := whatsapp.ContextWithDevice(t.Context(), whatsapp.NewDeviceInstance("device-1", nil, nil))
	chat := types.NewJID("123", types.DefaultUserServer)
	source := types.MessageSource{Chat: chat, Sender: chat}
	require.NoError(t, repo.CreateMessage(ctx, &events.Message{
		Info:    types.MessageInfo{MessageSource: source, ID: "target", Timestamp: time.Now()},
		Message: &waE2E.Message{Conversation: proto.String("private message")},
	}))

	require.NoError(t, repo.CreateMessage(t.Context(), &events.Message{
		Info: types.MessageInfo{MessageSource: source, ID: "revoke", Timestamp: time.Now()},
		Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_REVOKE.Enum(),
			Key:  &waCommon.MessageKey{ID: proto.String("target")},
		}},
	}))

	preserved, err := repo.GetMessageByIDAndDevice("device-1", "target")
	require.NoError(t, err)
	require.NotNil(t, preserved)
	require.Equal(t, "private message", preserved.Content)
}

func TestCreateMessageRevokeWithoutDeviceIgnoresGlobalClient(t *testing.T) {
	// InitWaCLI installs process-wide state with no reset API. Isolate it from other tests.
	if os.Getenv("TEST_REVOKE_GLOBAL_CLIENT") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), "TEST_REVOKE_GLOBAL_CLIENT=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	ctx := context.Background()
	repo := NewStorageRepository(openTestDB(t)).(*SQLiteRepository)
	require.NoError(t, repo.InitializeSchema())
	uri := sqlite.FormatChatStorageURI("file:"+filepath.Join(t.TempDir(), "whatsmeow.db"), true, true)
	container, err := sqlstore.New(ctx, sqlite.DriverName, uri, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Close() })
	client := whatsapp.InitWaCLI(ctx, container, nil, repo)
	globalJID := types.NewJID("456", types.DefaultUserServer)
	client.Store.ID = &globalJID
	require.Same(t, client, whatsapp.ClientFromContext(ctx))

	chat := types.NewJID("123", types.DefaultUserServer)
	source := types.MessageSource{Chat: chat, Sender: chat}
	require.NoError(t, repo.CreateMessage(ctx, &events.Message{
		Info:    types.MessageInfo{MessageSource: source, ID: "target", Timestamp: time.Now()},
		Message: &waE2E.Message{Conversation: proto.String("global message")},
	}))
	require.NoError(t, repo.CreateMessage(ctx, &events.Message{
		Info: types.MessageInfo{MessageSource: source, ID: "revoke", Timestamp: time.Now()},
		Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_REVOKE.Enum(),
			Key:  &waCommon.MessageKey{ID: proto.String("target")},
		}},
	}))

	preserved, err := repo.GetMessageByIDAndDevice(globalJID.String(), "target")
	require.NoError(t, err)
	require.NotNil(t, preserved)
	require.Equal(t, "global message", preserved.Content)
}

func TestCreateMessageRevokeIsDeviceScoped(t *testing.T) {
	for _, name := range []string{"direct", "wrapped"} {
		t.Run(name, func(t *testing.T) {
			repo := NewStorageRepository(openTestDB(t)).(*SQLiteRepository)
			require.NoError(t, repo.InitializeSchema())
			ctx := whatsapp.ContextWithDevice(t.Context(), whatsapp.NewDeviceInstance("device-1", nil, nil))
			other := whatsapp.ContextWithDevice(t.Context(), whatsapp.NewDeviceInstance("device-2", nil, nil))
			chat := types.NewJID("123", types.DefaultUserServer)
			source := types.MessageSource{Chat: chat, Sender: chat}
			original := &events.Message{
				Info:    types.MessageInfo{MessageSource: source, ID: "target", Timestamp: time.Now()},
				Message: &waE2E.Message{Conversation: proto.String("hello")},
			}
			require.NoError(t, repo.CreateMessage(ctx, original))
			require.NoError(t, repo.CreateMessage(other, original))
			stored, err := repo.GetMessageByIDAndDevice("device-1", "target")
			require.NoError(t, err)
			require.NotNil(t, stored)

			revoke := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
				Type: waE2E.ProtocolMessage_REVOKE.Enum(),
				Key:  &waCommon.MessageKey{ID: proto.String("target")},
			}}
			if name == "wrapped" {
				revoke = &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: revoke}}
			}
			require.NoError(t, repo.CreateMessage(ctx, &events.Message{
				Info:    types.MessageInfo{MessageSource: source, ID: "revoke", Timestamp: time.Now()},
				Message: revoke,
			}))

			for _, id := range []string{"target", "revoke"} {
				got, err := repo.GetMessageByIDAndDevice("device-1", id)
				require.NoError(t, err)
				require.Nil(t, got)
			}
			preserved, err := repo.GetMessageByIDAndDevice("device-2", "target")
			require.NoError(t, err)
			require.NotNil(t, preserved)
			require.Equal(t, "hello", preserved.Content)
		})
	}
}
