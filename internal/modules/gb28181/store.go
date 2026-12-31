package gb28181

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/gb28181/internal/sqlcgen"
)

// maxPasswordLength bounds the Digest secret before encryption, counted in
// characters so it matches the API's `max=128` binding rule (the validator counts
// runes, not bytes). GB28181 devices commonly use short numeric passwords, so this
// is an upper bound only.
const maxPasswordLength = 128

// Cipher is the narrow view of camera.Cipher that this domain needs. It is
// declared here rather than imported so the dependency direction stays
// gb28181 -> (interface) and camera never learns about GB28181.
type Cipher interface {
	Encrypt(plaintext []byte, aad string) ([]byte, error)
	Decrypt(ciphertext []byte, aad string) ([]byte, error)
}

// EncryptedDataProbe is implemented by any domain holding data protected by
// camera.key. The host aggregates these before deciding whether a missing key file
// may be regenerated: regenerating after a GB-only database would silently destroy
// every device credential.
type EncryptedDataProbe interface {
	HasExistingEncryptedData(ctx context.Context) (bool, error)
}

// Device is a pre-provisioned GB28181 device. The encrypted password is never part
// of this struct's API projection: it does not cross the API boundary or reach logs.
type Device struct {
	DeviceID     string
	Name         string
	Manufacturer *string
	Model        *string
	Firmware     *string
	Transport    string
	RemoteAddr   *string
	// ExpiresSeconds is the lease in force: the pre-provisioned value acts as the
	// default when a device omits Expires, and every accepted REGISTER overwrites it
	// with what the device actually asked for (the sweeper enforces this value).
	ExpiresSeconds int
	State          string
	// ChannelCount is a projection, not a column: only the list endpoint fills it, so
	// the SIP path does not pay for a count nobody reads.
	ChannelCount    int
	LastKeepaliveAt *time.Time
	RegisteredAt    *time.Time
	EncryptedPass   []byte
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// DeviceUpsert is one pre-provisioning write. Pointer fields distinguish "not
// provided" (keep the stored value) from "provided" (overwrite).
type DeviceUpsert struct {
	DeviceID       string
	Name           *string
	Password       *string
	Transport      *string
	ExpiresSeconds *int
}

// ConfigRepository persists the singleton configuration row.
type ConfigRepository interface {
	GetConfig(ctx context.Context) (*Config, error)
	SaveConfig(ctx context.Context, cfg Config) (*Config, error)
}

// DeviceStore persists the device allowlist and answers key-integrity questions.
type DeviceStore interface {
	EncryptedDataProbe
	UpsertDevice(ctx context.Context, upd DeviceUpsert) (*Device, error)
	GetDevice(ctx context.Context, deviceID string) (*Device, error)
	ListDevices(ctx context.Context) ([]Device, error)
	DeleteDevice(ctx context.Context, deviceID string) error
	DeviceCounts(ctx context.Context) (total, online int64, err error)
}

// ChannelStore persists device channels and manages camera bindings.
type ChannelStore interface {
	SyncChannels(ctx context.Context, deviceID string, channels []Channel) error
	ListChannels(ctx context.Context, deviceID string) ([]Channel, error)
	GetChannel(ctx context.Context, deviceID, channelID string) (*Channel, error)
	BindChannelCamera(ctx context.Context, deviceID, channelID, cameraID string) error
}

type Store struct {
	dbProvider database.SQLProvider
	cipher     Cipher
}

// NewStore constructs the repository. It performs no I/O: the database may not be
// open yet, and the cipher is not initialized until the runtime lifecycle starts.
func NewStore(dbProvider database.SQLProvider, cipher Cipher) *Store {
	return &Store{dbProvider: dbProvider, cipher: cipher}
}

func (s *Store) db() (*sql.DB, error) {
	if s.dbProvider == nil {
		return nil, errors.New("database provider is nil")
	}
	db := s.dbProvider.SQLDB()
	if db == nil {
		return nil, errors.New("database is not ready")
	}
	return db, nil
}

// GetConfig reads the singleton row. A missing row falls back to DefaultConfig without writing.
func (s *Store) GetConfig(ctx context.Context) (*Config, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetGB28181Config(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		fallback := DefaultConfig()
		return &fallback, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read gb28181 config: %w", err)
	}
	cfg := mapGBConfig(row)
	return &cfg, nil
}

// SaveConfig writes the whole configuration atomically.
func (s *Store) SaveConfig(ctx context.Context, cfg Config) (*Config, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	cfg = cfg.Normalize()
	cfg.ID = ConfigSingletonID
	cfg.UpdatedAt = now

	if err := sqlcgen.New(db).UpsertGB28181Config(ctx, sqlcgen.UpsertGB28181ConfigParams{
		Enabled:                 boolToInt64(cfg.Enabled),
		SipID:                   cfg.SIPID,
		SipRealm:                cfg.SIPRealm,
		SipListen:               cfg.SIPListen,
		SipTransport:            cfg.SIPTransport,
		SecurityProfile:         cfg.SecurityProfile,
		MediaBindAddress:        cfg.MediaBindAddress,
		MediaAdvertisedIp:       cfg.MediaAdvertisedIP,
		RtpPortMin:              int64(cfg.RTPPortMin),
		RtpPortMax:              int64(cfg.RTPPortMax),
		RequireRegisteredDevice: boolToInt64(cfg.RequireRegisteredDevice),
		UpdatedAt:               cfg.UpdatedAt,
	}); err != nil {
		return nil, fmt.Errorf("save gb28181 config: %w", err)
	}
	return &cfg, nil
}

// UpsertDevice creates or updates a pre-provisioned device.
func (s *Store) UpsertDevice(ctx context.Context, upd DeviceUpsert) (*Device, error) {
	if err := validateDeviceUpsert(upd); err != nil {
		return nil, err
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	if s.cipher == nil {
		return nil, apperr.Internal(CodeRuntimeNotReady, "encryption cipher is not initialized", nil)
	}

	var saved Device
	err = database.WithTx(ctx, db, func(tx *sql.Tx) error {
		return s.upsertDeviceTx(ctx, sqlcgen.New(tx), upd, &saved)
	})
	if err != nil {
		return nil, err
	}
	return &saved, nil
}

func validateDeviceUpsert(upd DeviceUpsert) error {
	if err := validateDeviceID(strings.TrimSpace(upd.DeviceID)); err != nil {
		return err
	}
	if upd.Transport != nil {
		transport := strings.ToLower(strings.TrimSpace(*upd.Transport))
		if transport != TransportUDP && transport != TransportTCP {
			return apperr.Invalid(CodeTransportInvalid,
				"device transport must be udp or tcp", nil)
		}
	}
	if upd.ExpiresSeconds != nil && *upd.ExpiresSeconds < 60 {
		return apperr.Invalid(CodeConfigInvalid,
			"expiresSeconds must be at least 60", nil)
	}
	return nil
}

func (s *Store) upsertDeviceTx(
	ctx context.Context,
	q *sqlcgen.Queries,
	upd DeviceUpsert,
	saved *Device,
) error {
	deviceID := strings.TrimSpace(upd.DeviceID)
	existing, exists, err := readDeviceForUpdate(ctx, q, deviceID)
	if err != nil {
		return err
	}
	next := mergeDeviceWrite(existing, upd, exists, time.Now().UTC())
	if err := s.applyDevicePassword(&next, upd, exists); err != nil {
		return err
	}
	if err := q.UpsertGBDevice(ctx, sqlcgen.UpsertGBDeviceParams{
		DeviceID:          next.DeviceID,
		Name:              next.Name,
		Manufacturer:      toNullString(next.Manufacturer),
		Model:             toNullString(next.Model),
		Firmware:          toNullString(next.Firmware),
		Transport:         next.Transport,
		RemoteAddr:        toNullString(next.RemoteAddr),
		ExpiresSeconds:    int64(next.ExpiresSeconds),
		State:             next.State,
		LastKeepaliveAt:   toNullTime(next.LastKeepaliveAt),
		RegisteredAt:      toNullTime(next.RegisteredAt),
		EncryptedPassword: next.EncryptedPass,
		CreatedAt:         next.CreatedAt,
		UpdatedAt:         next.UpdatedAt,
	}); err != nil {
		return fmt.Errorf("save gb device %s: %w", deviceID, err)
	}
	*saved = next
	return nil
}

func readDeviceForUpdate(ctx context.Context, q *sqlcgen.Queries, deviceID string) (Device, bool, error) {
	row, err := q.GetGBDeviceByID(ctx, deviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, false, nil
	}
	if err != nil {
		return Device{}, false, fmt.Errorf("read gb device %s: %w", deviceID, err)
	}
	return mapGBDevice(row), true, nil
}

func mergeDeviceWrite(existing Device, upd DeviceUpsert, exists bool, now time.Time) Device {
	merged := existing
	merged.DeviceID = strings.TrimSpace(upd.DeviceID)
	if upd.Name != nil {
		merged.Name = strings.TrimSpace(*upd.Name)
	}
	if !exists {
		merged.State = DeviceStateOffline
		merged.CreatedAt = now
		merged.applyDefaults()
	}
	if upd.Transport != nil {
		merged.Transport = strings.ToLower(strings.TrimSpace(*upd.Transport))
	}
	if upd.ExpiresSeconds != nil {
		merged.ExpiresSeconds = *upd.ExpiresSeconds
	}
	merged.UpdatedAt = now
	return merged
}

func (s *Store) applyDevicePassword(device *Device, upd DeviceUpsert, exists bool) error {
	if upd.Password == nil {
		if exists {
			return nil
		}
		return apperr.Invalid(CodePasswordRequired,
			"a new device must be provisioned with a Digest password", nil)
	}
	password := *upd.Password
	if password == "" {
		return apperr.Invalid(CodePasswordRequired, "password must not be empty", nil)
	}
	if utf8.RuneCountInString(password) > maxPasswordLength {
		return apperr.Invalid(CodePasswordRequired,
			fmt.Sprintf("password must not exceed %d characters", maxPasswordLength), nil)
	}
	encrypted, err := s.cipher.Encrypt([]byte(password), deviceCredentialsAAD(device.DeviceID))
	if err != nil {
		return fmt.Errorf("encrypt gb device password: %w", err)
	}
	device.EncryptedPass = encrypted
	return nil
}

func (d *Device) applyDefaults() {
	if d.Transport == "" {
		d.Transport = TransportUDP
	}
	if d.ExpiresSeconds == 0 {
		d.ExpiresSeconds = DefaultExpiresSeconds
	}
}

// GetDevice returns one device without its ciphertext.
func (s *Store) GetDevice(ctx context.Context, deviceID string) (*Device, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetGBDeviceByID(ctx, deviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apperr.NotFound(CodeDeviceNotFound, "GB28181 device not found", nil)
	}
	if err != nil {
		return nil, fmt.Errorf("read gb device %s: %w", deviceID, err)
	}
	device := mapGBDevice(row)
	device.EncryptedPass = nil
	return &device, nil
}

// ListDevices returns the allowlist ordered by device ID.
func (s *Store) ListDevices(ctx context.Context) ([]Device, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	rows, err := q.ListGBDevices(ctx)
	if err != nil {
		return nil, fmt.Errorf("list gb devices: %w", err)
	}
	counts, err := q.CountGBChannelsByDevice(ctx)
	if err != nil {
		return nil, fmt.Errorf("count gb channels per device: %w", err)
	}
	countMap := make(map[string]int, len(counts))
	for _, c := range counts {
		countMap[c.DeviceID] = int(c.Count)
	}

	devices := make([]Device, len(rows))
	for i, row := range rows {
		d := mapGBDevice(row)
		d.EncryptedPass = nil
		d.ChannelCount = countMap[d.DeviceID]
		devices[i] = d
	}
	return devices, nil
}

// HasExistingEncryptedData reports whether any device password ciphertext exists.
func (s *Store) HasExistingEncryptedData(ctx context.Context) (bool, error) {
	db, err := s.db()
	if err != nil {
		return false, err
	}
	count, err := sqlcgen.New(db).CountGBDevicesWithPassword(ctx)
	if err != nil {
		return false, fmt.Errorf("check gb device credentials: %w", err)
	}
	return count > 0, nil
}

// DeviceCounts returns the allowlist size and how many devices are currently registered.
func (s *Store) DeviceCounts(ctx context.Context) (total, online int64, err error) {
	db, err := s.db()
	if err != nil {
		return 0, 0, err
	}
	q := sqlcgen.New(db)
	total, err = q.CountGBDevices(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("count gb devices: %w", err)
	}
	online, err = q.CountOnlineGBDevices(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("count online gb devices: %w", err)
	}
	return total, online, nil
}

// Registration is the outcome of an accepted REGISTER that must be persisted.
type Registration struct {
	DeviceID       string
	Transport      string
	RemoteAddr     string
	ExpiresSeconds int
	RegisteredAt   time.Time
}

// MarkRegistered records a successful REGISTER.
func (s *Store) MarkRegistered(ctx context.Context, registration Registration) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	at := registration.RegisteredAt.UTC()
	affected, err := sqlcgen.New(db).MarkGBDeviceRegistered(ctx, sqlcgen.MarkGBDeviceRegisteredParams{
		RemoteAddr:     sql.NullString{String: registration.RemoteAddr, Valid: true},
		Transport:      registration.Transport,
		ExpiresSeconds: int64(registration.ExpiresSeconds),
		RegisteredAt:   sql.NullTime{Time: at, Valid: true},
		UpdatedAt:      at,
		DeviceID:       registration.DeviceID,
	})
	if err != nil {
		return fmt.Errorf("mark gb device %s registered: %w", registration.DeviceID, err)
	}
	if affected == 0 {
		return apperr.NotFound(CodeDeviceNotFound, "GB28181 device not found", nil)
	}
	return nil
}

// MarkUnregistered clears a registration.
func (s *Store) MarkUnregistered(ctx context.Context, deviceID string, at time.Time) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	if err := sqlcgen.New(db).MarkGBDeviceUnregistered(ctx, sqlcgen.MarkGBDeviceUnregisteredParams{
		UpdatedAt: at.UTC(),
		DeviceID:  deviceID,
	}); err != nil {
		return fmt.Errorf("mark gb device %s unregistered: %w", deviceID, err)
	}
	return nil
}

// TouchKeepalive records a keepalive for an online device.
func (s *Store) TouchKeepalive(ctx context.Context, deviceID string, at time.Time) (bool, error) {
	db, err := s.db()
	if err != nil {
		return false, err
	}
	ts := at.UTC()
	affected, err := sqlcgen.New(db).TouchGBDeviceKeepalive(ctx, sqlcgen.TouchGBDeviceKeepaliveParams{
		LastKeepaliveAt: sql.NullTime{Time: ts, Valid: true},
		UpdatedAt:       ts,
		DeviceID:        deviceID,
	})
	if err != nil {
		return false, fmt.Errorf("record gb device %s keepalive: %w", deviceID, err)
	}
	return affected > 0, nil
}

// ResetOnlineStates clears registrations left behind by a previous process.
func (s *Store) ResetOnlineStates(ctx context.Context, at time.Time) (int64, error) {
	db, err := s.db()
	if err != nil {
		return 0, err
	}
	affected, err := sqlcgen.New(db).ResetOnlineGBDevices(ctx, at.UTC())
	if err != nil {
		return 0, fmt.Errorf("reset online gb devices: %w", err)
	}
	return affected, nil
}

// SweepStale takes devices offline whose registration expired or whose keepalives stopped.
func (s *Store) SweepStale(
	ctx context.Context,
	now time.Time,
	keepaliveTimeout time.Duration,
	grace time.Duration,
) (int64, error) {
	db, err := s.db()
	if err != nil {
		return 0, err
	}
	q := sqlcgen.New(db)
	online, err := q.ListOnlineGBDevicesForSweep(ctx)
	if err != nil {
		return 0, fmt.Errorf("list online gb devices: %w", err)
	}

	stale := make([]string, 0, len(online))
	for _, device := range online {
		if !device.RegisteredAt.Valid {
			stale = append(stale, device.DeviceID)
			continue
		}
		expiry := device.RegisteredAt.Time.Add(time.Duration(device.ExpiresSeconds)*time.Second + grace)
		if !now.Before(expiry) {
			stale = append(stale, device.DeviceID)
			continue
		}
		lastSeen := device.RegisteredAt.Time
		if device.LastKeepaliveAt.Valid && device.LastKeepaliveAt.Time.After(lastSeen) {
			lastSeen = device.LastKeepaliveAt.Time
		}
		if keepaliveTimeout > 0 && now.Sub(lastSeen) > keepaliveTimeout {
			stale = append(stale, device.DeviceID)
		}
	}
	if len(stale) == 0 {
		return 0, nil
	}
	affected, err := q.MarkGBDevicesOfflineByIDs(ctx, sqlcgen.MarkGBDevicesOfflineByIDsParams{
		UpdatedAt: now.UTC(),
		DeviceIds: stale,
	})
	if err != nil {
		return 0, fmt.Errorf("mark stale gb devices offline: %w", err)
	}
	return affected, nil
}

func (s *Store) deviceForAuthentication(
	ctx context.Context,
	deviceID string,
) (*Device, string, error) {
	db, err := s.db()
	if err != nil {
		return nil, "", err
	}
	if s.cipher == nil {
		return nil, "", apperr.Internal(CodeRuntimeNotReady, "encryption cipher is not initialized", nil)
	}
	row, err := sqlcgen.New(db).GetGBDeviceAuthByID(ctx, deviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", apperr.NotFound(CodeDeviceNotFound, "GB28181 device not found", nil)
	}
	if err != nil {
		return nil, "", fmt.Errorf("read gb device %s credential: %w", deviceID, err)
	}
	if len(row.EncryptedPassword) == 0 {
		return nil, "", apperr.Internal(
			CodePasswordRequired,
			"GB28181 device has no Digest password",
			nil,
		)
	}
	plaintext, decErr := s.cipher.Decrypt(row.EncryptedPassword, deviceCredentialsAAD(deviceID))
	if decErr != nil {
		return nil, "", fmt.Errorf("decrypt gb device %s credential: %w", deviceID, decErr)
	}
	return &Device{
		DeviceID:       row.DeviceID,
		ExpiresSeconds: int(row.ExpiresSeconds),
	}, string(plaintext), nil
}

const channelDeleteChunkSize = 200

// SyncChannels reconciles the stored catalog of one device with the catalog it just reported.
func (s *Store) SyncChannels(ctx context.Context, deviceID string, channels []Channel) error {
	for _, ch := range channels {
		if ch.DeviceID != deviceID {
			return apperr.Invalid(CodeDeviceIDInvalid, "channel deviceId does not match target device", nil)
		}
		if !IsGB28181ID(ch.ChannelID) {
			return apperr.Invalid(CodeChannelIDInvalid, "channelId must be 20 digits", nil)
		}
	}

	db, err := s.db()
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	reported := make(map[string]struct{}, len(channels))
	for _, ch := range channels {
		reported[ch.ChannelID] = struct{}{}
	}

	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		for _, ch := range channels {
			if err := q.UpsertGBChannel(ctx, sqlcgen.UpsertGBChannelParams{
				DeviceID:         ch.DeviceID,
				ChannelID:        ch.ChannelID,
				Name:             ch.Name,
				Manufacturer:     toNullString(ch.Manufacturer),
				Model:            toNullString(ch.Model),
				Owner:            toNullString(ch.Owner),
				CivilCode:        toNullString(ch.CivilCode),
				Address:          toNullString(ch.Address),
				Parental:         int64(ch.Parental),
				ParentID:         toNullString(ch.ParentID),
				SafetyWay:        toNullInt64(ch.SafetyWay),
				RegisterWay:      toNullInt64(ch.RegisterWay),
				PtzType:          toNullInt64(ch.PTZType),
				ResolutionWidth:  toNullInt64(ch.ResolutionWidth),
				ResolutionHeight: toNullInt64(ch.ResolutionHeight),
				CameraID:         toNullString(ch.CameraID),
				CreatedAt:        now,
				UpdatedAt:        now,
			}); err != nil {
				return fmt.Errorf("upsert gb channel %s/%s: %w", ch.DeviceID, ch.ChannelID, err)
			}
		}

		boundFree, err := q.ListUnboundGBChannelIDs(ctx, deviceID)
		if err != nil {
			return fmt.Errorf("list prunable gb channels for %s: %w", deviceID, err)
		}

		stale := make([]string, 0, len(boundFree))
		for _, id := range boundFree {
			if _, ok := reported[id]; !ok {
				stale = append(stale, id)
			}
		}
		for chunk := range slices.Chunk(stale, channelDeleteChunkSize) {
			if err := q.DeleteUnboundGBChannelsByIDs(ctx, sqlcgen.DeleteUnboundGBChannelsByIDsParams{
				DeviceID:   deviceID,
				ChannelIds: chunk,
			}); err != nil {
				return fmt.Errorf("prune stale gb channels for %s: %w", deviceID, err)
			}
		}
		return nil
	})
}

// ListChannels returns all channels for a given device ordered by channel_id.
func (s *Store) ListChannels(ctx context.Context, deviceID string) ([]Channel, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}

	q := sqlcgen.New(db)
	count, err := q.CountGBDevicesByID(ctx, deviceID)
	if err != nil {
		return nil, fmt.Errorf("check device %s: %w", deviceID, err)
	}
	if count == 0 {
		return nil, apperr.NotFound(CodeDeviceNotFound, "GB28181 device not found", nil)
	}

	rows, err := q.ListGBChannelsByDevice(ctx, deviceID)
	if err != nil {
		return nil, fmt.Errorf("list gb channels for %s: %w", deviceID, err)
	}
	channels := make([]Channel, len(rows))
	for i, row := range rows {
		channels[i] = mapGBChannel(row)
	}
	return channels, nil
}

// GetChannel returns a single channel by composite key.
func (s *Store) GetChannel(ctx context.Context, deviceID, channelID string) (*Channel, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetGBChannel(ctx, sqlcgen.GetGBChannelParams{
		DeviceID:  deviceID,
		ChannelID: channelID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apperr.NotFound(CodeChannelNotFound, "GB28181 channel not found", nil)
	}
	if err != nil {
		return nil, fmt.Errorf("read gb channel %s/%s: %w", deviceID, channelID, err)
	}
	ch := mapGBChannel(row)
	return &ch, nil
}

// BindChannelCamera associates a channel with a created camera record.
func (s *Store) BindChannelCamera(
	ctx context.Context,
	deviceID string,
	channelID string,
	cameraID string,
) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	q := sqlcgen.New(db)
	affected, err := q.BindGBChannelCamera(ctx, sqlcgen.BindGBChannelCameraParams{
		CameraID:  sql.NullString{String: cameraID, Valid: true},
		UpdatedAt: time.Now().UTC(),
		DeviceID:  deviceID,
		ChannelID: channelID,
	})
	if err != nil {
		return fmt.Errorf("bind gb channel camera: %w", err)
	}
	if affected == 0 {
		exists, countErr := q.CountGBChannel(ctx, sqlcgen.CountGBChannelParams{
			DeviceID:  deviceID,
			ChannelID: channelID,
		})
		if countErr != nil {
			return fmt.Errorf("check gb channel %s/%s before binding: %w", deviceID, channelID, countErr)
		}
		if exists == 0 {
			return apperr.NotFound(CodeChannelNotFound, "GB28181 channel not found", nil)
		}
		return apperr.Conflict(CodeChannelAlreadyBound, "channel is already bound to a camera", nil)
	}
	return nil
}

// DeleteDevice removes a device, its catalog rows (FK ON DELETE CASCADE) and its
// pre-provisioned credential, provided none of its channels are bound to a camera.
func (s *Store) DeleteDevice(ctx context.Context, deviceID string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		boundCount, err := q.CountBoundGBChannelsByDevice(ctx, deviceID)
		if err != nil {
			return fmt.Errorf("check bound cameras for %s: %w", deviceID, err)
		}
		if boundCount > 0 {
			return apperr.Conflict(
				CodeCameraBound,
				"device has bound cameras; unbind or delete cameras first",
				nil,
			)
		}

		affected, err := q.DeleteGBDeviceByID(ctx, deviceID)
		if err != nil {
			return fmt.Errorf("delete gb device %s: %w", deviceID, err)
		}
		if affected == 0 {
			return apperr.NotFound(CodeDeviceNotFound, "GB28181 device not found", nil)
		}
		return nil
	})
}

func mapGBConfig(row sqlcgen.Gb28181Config) Config {
	return Config{
		ID:                      row.ID,
		Enabled:                 row.Enabled != 0,
		SIPID:                   row.SipID,
		SIPRealm:                row.SipRealm,
		SIPListen:               row.SipListen,
		SIPTransport:            row.SipTransport,
		SecurityProfile:         row.SecurityProfile,
		MediaBindAddress:        row.MediaBindAddress,
		MediaAdvertisedIP:       row.MediaAdvertisedIp,
		RTPPortMin:              int(row.RtpPortMin),
		RTPPortMax:              int(row.RtpPortMax),
		RequireRegisteredDevice: row.RequireRegisteredDevice != 0,
		UpdatedAt:               row.UpdatedAt,
	}
}

func mapGBDevice(row sqlcgen.GbDevice) Device {
	return Device{
		DeviceID:        row.DeviceID,
		Name:            row.Name,
		Manufacturer:    fromNullString(row.Manufacturer),
		Model:           fromNullString(row.Model),
		Firmware:        fromNullString(row.Firmware),
		Transport:       row.Transport,
		RemoteAddr:      fromNullString(row.RemoteAddr),
		ExpiresSeconds:  int(row.ExpiresSeconds),
		State:           row.State,
		LastKeepaliveAt: fromNullTime(row.LastKeepaliveAt),
		RegisteredAt:    fromNullTime(row.RegisteredAt),
		EncryptedPass:   row.EncryptedPassword,
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
	}
}

func mapGBChannel(row sqlcgen.GbChannel) Channel {
	return Channel{
		DeviceID:         row.DeviceID,
		ChannelID:        row.ChannelID,
		Name:             row.Name,
		Manufacturer:     fromNullString(row.Manufacturer),
		Model:            fromNullString(row.Model),
		Owner:            fromNullString(row.Owner),
		CivilCode:        fromNullString(row.CivilCode),
		Address:          fromNullString(row.Address),
		Parental:         int(row.Parental),
		ParentID:         fromNullString(row.ParentID),
		SafetyWay:        fromNullInt64(row.SafetyWay),
		RegisterWay:      fromNullInt64(row.RegisterWay),
		PTZType:          fromNullInt64(row.PtzType),
		ResolutionWidth:  fromNullInt64(row.ResolutionWidth),
		ResolutionHeight: fromNullInt64(row.ResolutionHeight),
		CameraID:         fromNullString(row.CameraID),
		CreatedAt:        row.CreatedAt,
		UpdatedAt:        row.UpdatedAt,
	}
}

func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func toNullString(s *string) sql.NullString {
	if s == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *s, Valid: true}
}

func fromNullString(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func toNullInt64(v *int) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

func fromNullInt64(ni sql.NullInt64) *int {
	if !ni.Valid {
		return nil
	}
	v := int(ni.Int64)
	return &v
}

func toNullTime(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC(), Valid: true}
}

func fromNullTime(nt sql.NullTime) *time.Time {
	if !nt.Valid {
		return nil
	}
	t := nt.Time
	return &t
}
