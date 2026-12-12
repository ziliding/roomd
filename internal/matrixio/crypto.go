package matrixio

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// EnableEncryption gives the bot an Olm device for end-to-end encrypted rooms
// (docs/design/e2ee.md): the device of its access token, with keys that live
// in the SQLite store at path, encrypted with pickleKey. The first start
// creates the keys and uploads them; later starts load them. It fails when
// the server holds keys for the device that the store does not (another
// client used this token's device, or the store was lost): the bot then
// needs a fresh access token. Call it before CheckRooms and Listen.
func (s *Sender) EnableEncryption(ctx context.Context, path string, pickleKey []byte, log *slog.Logger) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("encryption store: %w", err)
	}
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return fmt.Errorf("encryption store: %w", err)
	}
	db, err := dbutil.NewWithDB(raw, "sqlite3")
	if err != nil {
		raw.Close()
		return fmt.Errorf("encryption store: %w", err)
	}
	helper, err := cryptohelper.NewCryptoHelper(s.cli, pickleKey, db)
	if err != nil {
		raw.Close()
		return fmt.Errorf("encryption for %s: %w", s.cli.UserID, err)
	}
	// One account per device: after a fresh token, the store starts a new
	// account for the new device next to the old one.
	helper.DBAccountID = string(s.cli.DeviceID)
	helper.DecryptErrorCallback = func(evt *event.Event, err error) {
		log.Warn("could not decrypt a message", "room", evt.RoomID, "sender", evt.Sender, "event", evt.ID, "err", err)
	}
	if err := helper.Init(ctx); err != nil {
		_ = helper.Close()
		if foreignKeys(err) {
			return fmt.Errorf("encryption for %s: device %s has keys on the server that roomd's store does not hold "+
				"(another client used this token's device, or the store was lost); give the bot a fresh access token "+
				"made by deploy/new-token.sh: %w", s.cli.UserID, s.cli.DeviceID, err)
		}
		return fmt.Errorf("encryption for %s: %w", s.cli.UserID, err)
	}
	s.cli.Crypto = helper
	s.cli.Store = &freshFilterStore{SyncStore: s.cli.Store}
	s.crypto = helper
	log.Info("encryption ready", "as", s.cli.UserID, "device", s.cli.DeviceID)
	return nil
}

// foreignKeys reports whether cryptohelper refused the device because the
// server's keys for it are not the store's.
func foreignKeys(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "there are keys on the server") ||
		strings.Contains(msg, "keys seem to have disappeared from the server") ||
		strings.Contains(msg, "mismatching identity key on server")
}

// Close releases the encryption store (a no-op while encryption is off).
func (s *Sender) Close() error {
	if s.crypto == nil {
		return nil
	}
	return s.crypto.Close()
}

// freshFilterStore keeps the since-token in the encryption store, so the
// to-device queue and device-list changes carry over a restart, and the
// filter id in memory, so every start uploads the filter for the rooms
// configured now.
type freshFilterStore struct {
	mautrix.SyncStore
	mu     sync.Mutex
	filter string
}

func (f *freshFilterStore) SaveFilterID(_ context.Context, _ id.UserID, filterID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filter = filterID
	return nil
}

func (f *freshFilterStore) LoadFilterID(context.Context, id.UserID) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.filter, nil
}

// encryptedRoom reports whether a message to room must be encrypted: the
// bot has encryption on and the room's state says the room is encrypted.
func (s *Sender) encryptedRoom(ctx context.Context, room id.RoomID) (bool, error) {
	if s.crypto == nil {
		return false, nil
	}
	enc, err := s.cli.StateStore.IsEncrypted(ctx, room)
	if err != nil {
		return false, fmt.Errorf("checking whether room %s is encrypted: %w", room, err)
	}
	return enc, nil
}

// prepareRoom readies a room the bot has joined. An encrypted room needs
// encryption on. With encryption on, the room's members are loaded into the
// state store, so room keys reach every member's devices.
func prepareRoom(ctx context.Context, s *Sender, room id.RoomID) error {
	var enc event.EncryptionEventContent
	err := s.cli.StateEvent(ctx, room, event.StateEncryption, "", &enc)
	switch {
	case err != nil && !errors.Is(err, mautrix.MNotFound):
		return fmt.Errorf("room %s: %s checking encryption: %w", room, s.cli.UserID, err)
	case err == nil && enc.Algorithm != "" && s.crypto == nil:
		return fmt.Errorf("room %s is end-to-end encrypted (%s); turn on encryption in roomd.yaml (encryption.enabled) for roomd to work in it", room, enc.Algorithm)
	case s.crypto == nil:
		return nil
	}
	if _, err := s.cli.Members(ctx, room); err != nil {
		return fmt.Errorf("room %s: %s loading members for encryption: %w", room, s.cli.UserID, err)
	}
	return nil
}

// decryptMedia decrypts an encrypted room's file with key, the JSON file
// info ImageRef.Key holds; it checks the file's hash.
func decryptMedia(data []byte, key string) ([]byte, error) {
	var f attachment.EncryptedFile
	if err := json.Unmarshal([]byte(key), &f); err != nil {
		return nil, fmt.Errorf("reading the file's decryption info: %w", err)
	}
	if err := f.DecryptInPlace(data); err != nil {
		return nil, fmt.Errorf("decrypting the file: %w", err)
	}
	return data, nil
}

// CrossSignDevice makes the bot's device trusted by its own account: it signs
// the device with the account's self-signing key, which it reads from secret
// storage with recoveryKey, and uploads the signature. A device the server
// already shows signed by that key is left as it is, and then recoveryKey is
// not used. With recoveryKey "" an unsigned device is logged as a warning.
// The account's cross-signing keys must exist (Element sets them up); the
// private keys are dropped once the signature is uploaded. Call it after
// EnableEncryption.
func (s *Sender) CrossSignDevice(ctx context.Context, recoveryKey string, log *slog.Logger) error {
	user, device := s.cli.UserID, s.cli.DeviceID
	l := log.With("as", user, "device", device)
	q, err := s.cli.QueryKeys(ctx, &mautrix.ReqQueryKeys{DeviceKeys: mautrix.DeviceKeysRequest{user: {device}}})
	if err != nil {
		return fmt.Errorf("cross-signing %s: reading its keys: %w", user, err)
	}
	ssk := firstKey(q.SelfSigningKeys[user].Keys)
	if ssk == "" {
		return fmt.Errorf("cross-signing %s: the account has no cross-signing keys; set them up by logging in to the account in Element once", user)
	}
	if q.DeviceKeys[user][device].Signatures[user][id.NewKeyID(id.KeyAlgorithmEd25519, ssk.String())] != "" {
		l.Info("device is cross-signed")
		return nil
	}
	if recoveryKey == "" {
		l.Warn("device is not cross-signed, so Element marks this bot's messages as from an unverified device; set the bot's recovery_key_env")
		return nil
	}
	mach := s.crypto.Machine()
	keyID, keyData, err := mach.SSSS.GetDefaultKeyData(ctx)
	if err != nil {
		return fmt.Errorf("cross-signing %s: reading secret storage: %w", user, err)
	}
	key, err := keyData.VerifyRecoveryKey(keyID, recoveryKey)
	if err != nil {
		return fmt.Errorf("cross-signing %s: the recovery key does not open the account's secret storage: %w", user, err)
	}
	if err := mach.FetchCrossSigningKeysFromSSSS(ctx, key); err != nil {
		return fmt.Errorf("cross-signing %s: reading the cross-signing keys from secret storage: %w", user, err)
	}
	defer func() { mach.CrossSigningKeys = nil }()
	if got := mach.CrossSigningKeys.SelfSigningKey.PublicKey(); got != ssk {
		return fmt.Errorf("cross-signing %s: secret storage holds self-signing key %s, but the account publishes %s (were the keys reset?)", user, got, ssk)
	}
	if err := mach.SignOwnDevice(ctx, mach.OwnIdentity()); err != nil {
		return fmt.Errorf("cross-signing %s: %w", user, err)
	}
	l.Info("device cross-signed")
	return nil
}

// firstKey returns one of a cross-signing key set's keys (each holds one).
func firstKey(keys map[id.KeyID]id.Ed25519) id.Ed25519 {
	for _, k := range keys {
		return k
	}
	return ""
}
