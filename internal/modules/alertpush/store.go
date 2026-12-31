package alertpush

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/alertpush/internal/sqlcgen"
)

var (
	ErrDestinationNotFound     = errors.New("alert destination not found")
	ErrDestinationNameConflict = errors.New("alert destination name conflict")
	ErrClientIDConflict        = errors.New("mqtt client id conflict")
	ErrMaxDestinationsReached  = errors.New("maximum alert destination limit reached")
)

// Cipher defines symmetric encryption capability for credentials.
type Cipher interface {
	Encrypt(plaintext []byte, aad string) ([]byte, error)
	Decrypt(ciphertext []byte, aad string) ([]byte, error)
}

// Store handles persistence operations for alert destinations.
type Store struct {
	dbProvider database.SQLProvider
	cipher     Cipher
}

// NewStore creates a new Store instance.
func NewStore(dbProvider database.SQLProvider, cipher Cipher) *Store {
	return &Store{
		dbProvider: dbProvider,
		cipher:     cipher,
	}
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

// HasExistingEncryptedData reports whether any destination holds encrypted secrets.
// Implements camera.EncryptedDataProbe to prevent key regeneration while data exists.
func (s *Store) HasExistingEncryptedData(ctx context.Context) (bool, error) {
	db, err := s.db()
	if err != nil {
		return false, err
	}
	count, err := sqlcgen.New(db).CountAlertDestinationsWithCiphertext(ctx)
	if err != nil {
		return false, fmt.Errorf("check alert destination ciphertext: %w", err)
	}
	return count > 0, nil
}

// EncryptSecret encrypts the given secret struct with AAD bound to alert-destination:<id>.
func (s *Store) EncryptSecret(id string, secret destinationSecret) ([]byte, error) {
	if s.cipher == nil {
		return nil, errors.New("cipher is not configured")
	}
	data, err := json.Marshal(secret)
	if err != nil {
		return nil, fmt.Errorf("marshal secret: %w", err)
	}
	aad := "alert-destination:" + id
	return s.cipher.Encrypt(data, aad)
}

// DecryptWebhookSecret decrypts ciphertext into webhookSecret.
func (s *Store) DecryptWebhookSecret(id string, ciphertext []byte) (*webhookSecret, error) {
	if len(ciphertext) == 0 {
		return &webhookSecret{}, nil
	}
	if s.cipher == nil {
		return nil, errors.New("cipher is not configured")
	}
	aad := "alert-destination:" + id
	plaintext, err := s.cipher.Decrypt(ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("decrypt webhook secret: %w", err)
	}
	var secret webhookSecret
	if err := json.Unmarshal(plaintext, &secret); err != nil {
		return nil, fmt.Errorf("unmarshal webhook secret: %w", err)
	}
	return &secret, nil
}

// DecryptMQTTSecret decrypts ciphertext into mqttSecret.
func (s *Store) DecryptMQTTSecret(id string, ciphertext []byte) (*mqttSecret, error) {
	if len(ciphertext) == 0 {
		return &mqttSecret{}, nil
	}
	if s.cipher == nil {
		return nil, errors.New("cipher is not configured")
	}
	aad := "alert-destination:" + id
	plaintext, err := s.cipher.Decrypt(ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("decrypt mqtt secret: %w", err)
	}
	var secret mqttSecret
	if err := json.Unmarshal(plaintext, &secret); err != nil {
		return nil, fmt.Errorf("unmarshal mqtt secret: %w", err)
	}
	return &secret, nil
}

// Create inserts a new alert destination.
func (s *Store) Create(ctx context.Context, dest *AlertDestination) error {
	return s.CreateWithLimit(ctx, dest, 0)
}

// CreateWithLimit atomically checks the destination count ceiling (when limit > 0)
// and inserts a new alert destination within one database transaction.
func (s *Store) CreateWithLimit(ctx context.Context, dest *AlertDestination, limit int) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	if !dest.EventsEnabled && !dest.HeartbeatEnabled {
		return fmt.Errorf("%w: at least one capability must be enabled", ErrInvalidConfig)
	}
	now := time.Now().UTC()
	dest.CreatedAt = now
	dest.UpdatedAt = now
	if dest.ImageMode == "" {
		dest.ImageMode = "url"
	}
	if dest.ConfigJSON == "" {
		dest.ConfigJSON = "{}"
	}
	if dest.FilterJSON == "" {
		dest.FilterJSON = "{}"
	}

	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		if limit > 0 {
			count, countErr := q.CountAlertDestinations(ctx)
			if countErr != nil {
				return fmt.Errorf("count alert destinations: %w", countErr)
			}
			if count >= int64(limit) {
				return ErrMaxDestinationsReached
			}
		}
		if err := q.CreateAlertDestination(ctx, sqlcgen.CreateAlertDestinationParams{
			ID:               dest.ID,
			Name:             dest.Name,
			ChannelType:      dest.ChannelType,
			Enabled:          dest.Enabled,
			ImageMode:        dest.ImageMode,
			MqttClientID:     toNullString(dest.MQTTClientID),
			ConfigJson:       dest.ConfigJSON,
			SecretCiphertext: dest.SecretCiphertext,
			FilterJson:       dest.FilterJSON,
			CreatedAt:        dest.CreatedAt,
			UpdatedAt:        dest.UpdatedAt,
			EventsEnabled:    dest.EventsEnabled,
			HeartbeatEnabled: dest.HeartbeatEnabled,
		}); err != nil {
			if conflictErr := classifyStoreConflict(err); conflictErr != nil {
				return conflictErr
			}
			return fmt.Errorf("create alert destination: %w", err)
		}
		return nil
	})
}

// Update updates an existing alert destination with explicit columns.
func (s *Store) Update(ctx context.Context, dest *AlertDestination) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	dest.UpdatedAt = time.Now().UTC()
	affected, err := sqlcgen.New(db).UpdateAlertDestination(ctx, sqlcgen.UpdateAlertDestinationParams{
		Name:             dest.Name,
		Enabled:          dest.Enabled,
		EventsEnabled:    dest.EventsEnabled,
		HeartbeatEnabled: dest.HeartbeatEnabled,
		ImageMode:        dest.ImageMode,
		MqttClientID:     toNullString(dest.MQTTClientID),
		ConfigJson:       dest.ConfigJSON,
		SecretCiphertext: dest.SecretCiphertext,
		FilterJson:       dest.FilterJSON,
		UpdatedAt:        dest.UpdatedAt,
		ID:               dest.ID,
	})
	if err != nil {
		if conflictErr := classifyStoreConflict(err); conflictErr != nil {
			return conflictErr
		}
		return fmt.Errorf("update alert destination: %w", err)
	}
	if affected == 0 {
		return ErrDestinationNotFound
	}
	return nil
}

func classifyStoreConflict(err error) error {
	if !database.IsUniqueConstraintError(err) {
		return nil
	}
	errStr := err.Error()
	if strings.Contains(errStr, "ux_alert_destinations_name") ||
		strings.Contains(errStr, "alert_destinations.name") {
		return ErrDestinationNameConflict
	}
	if strings.Contains(errStr, "ux_alert_destinations_mqtt_client_id") ||
		strings.Contains(errStr, "alert_destinations.mqtt_client_id") {
		return ErrClientIDConflict
	}
	return nil
}

// SetEnabled toggles destination enabled state.
func (s *Store) SetEnabled(ctx context.Context, id string, enabled bool) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	affected, err := sqlcgen.New(db).SetAlertDestinationEnabled(ctx, sqlcgen.SetAlertDestinationEnabledParams{
		Enabled:   enabled,
		UpdatedAt: time.Now().UTC(),
		ID:        id,
	})
	if err != nil {
		return fmt.Errorf("set alert destination enabled: %w", err)
	}
	if affected == 0 {
		return ErrDestinationNotFound
	}
	return nil
}

// GetByID queries a destination by primary key ID.
func (s *Store) GetByID(ctx context.Context, id string) (*AlertDestination, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetAlertDestinationByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDestinationNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get alert destination by id: %w", err)
	}
	dest := mapAlertDestination(row)
	return &dest, nil
}

// GetByName queries a destination by name.
func (s *Store) GetByName(ctx context.Context, name string) (*AlertDestination, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetAlertDestinationByName(ctx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDestinationNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get alert destination by name: %w", err)
	}
	dest := mapAlertDestination(row)
	return &dest, nil
}

// CheckMQTTClientIDConflict checks if another destination holds the clientID.
func (s *Store) CheckMQTTClientIDConflict(
	ctx context.Context,
	excludeID, clientID string,
) (bool, error) {
	if clientID == "" {
		return false, nil
	}
	db, err := s.db()
	if err != nil {
		return false, err
	}
	q := sqlcgen.New(db)
	cid := sql.NullString{String: clientID, Valid: true}
	var (
		count int64
		qErr  error
	)
	if excludeID != "" {
		count, qErr = q.CountMQTTClientIDConflictExcluding(ctx, sqlcgen.CountMQTTClientIDConflictExcludingParams{
			ChannelType:  ChannelTypeMQTT,
			MqttClientID: cid,
			ID:           excludeID,
		})
	} else {
		count, qErr = q.CountMQTTClientIDConflict(ctx, sqlcgen.CountMQTTClientIDConflictParams{
			ChannelType:  ChannelTypeMQTT,
			MqttClientID: cid,
		})
	}
	if qErr != nil {
		return false, fmt.Errorf("check mqtt client id conflict: %w", qErr)
	}
	return count > 0, nil
}

// List returns all alert destinations ordered by created_at asc.
func (s *Store) List(ctx context.Context) ([]*AlertDestination, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).ListAlertDestinations(ctx)
	if err != nil {
		return nil, fmt.Errorf("list alert destinations: %w", err)
	}
	return mapAlertDestinationPtrs(rows), nil
}

// ListEnabled returns all enabled alert destinations.
func (s *Store) ListEnabled(ctx context.Context) ([]*AlertDestination, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).ListEnabledAlertDestinations(ctx)
	if err != nil {
		return nil, fmt.Errorf("list enabled alert destinations: %w", err)
	}
	return mapAlertDestinationPtrs(rows), nil
}

// Delete removes an alert destination by ID.
func (s *Store) Delete(ctx context.Context, id string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	affected, err := sqlcgen.New(db).DeleteAlertDestination(ctx, id)
	if err != nil {
		return fmt.Errorf("delete alert destination: %w", err)
	}
	if affected == 0 {
		return ErrDestinationNotFound
	}
	return nil
}

func mapAlertDestination(row sqlcgen.AlertDestination) AlertDestination {
	var mqttClientID *string
	if row.MqttClientID.Valid {
		v := row.MqttClientID.String
		mqttClientID = &v
	}
	return AlertDestination{
		ID:               row.ID,
		Name:             row.Name,
		ChannelType:      row.ChannelType,
		Enabled:          row.Enabled,
		EventsEnabled:    row.EventsEnabled,
		HeartbeatEnabled: row.HeartbeatEnabled,
		ImageMode:        row.ImageMode,
		MQTTClientID:     mqttClientID,
		ConfigJSON:       row.ConfigJson,
		SecretCiphertext: row.SecretCiphertext,
		FilterJSON:       row.FilterJson,
		CreatedAt:        row.CreatedAt,
		UpdatedAt:        row.UpdatedAt,
	}
}

func mapAlertDestinationPtrs(rows []sqlcgen.AlertDestination) []*AlertDestination {
	res := make([]*AlertDestination, len(rows))
	for i, row := range rows {
		d := mapAlertDestination(row)
		res[i] = &d
	}
	return res
}

func toNullString(s *string) sql.NullString {
	if s == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *s, Valid: true}
}
